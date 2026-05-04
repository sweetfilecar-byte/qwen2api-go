package chatid

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"
)

// Entry holds a pre-warmed chat ID with its creation timestamp.
type Entry struct {
	ChatID    string
	CreatedAt time.Time
}

// Config holds pool tuning parameters.
type Config struct {
	TargetPerAccount int
	TTL              time.Duration
	DefaultModel     string
}

// Pool manages pre-created chat IDs per account to save 500ms~6s handshake latency.
type Pool struct {
	mu      sync.Mutex
	queues  map[string][]Entry // email → queue of chat IDs

	cfg Config

	// Function to create a new chat. Injected at construction.
	createChatFn func(ctx context.Context, token, model string) (string, error)

	// Function to get all valid accounts. Injected at construction.
	getAccountsFn func() []AccountInfo

	shutdown chan struct{}
	wg       sync.WaitGroup
}

// AccountInfo is the minimal account info needed by the pool.
type AccountInfo struct {
	Email string
	Token string
	Valid bool
}

// New creates a Chat ID warmup pool.
func New(cfg Config, createChatFn func(context.Context, string, string) (string, error), getAccountsFn func() []AccountInfo) *Pool {
	if cfg.TargetPerAccount <= 0 {
		cfg.TargetPerAccount = 5
	}
	if cfg.TTL <= 0 {
		cfg.TTL = 10 * time.Minute
	}
	if cfg.DefaultModel == "" {
		cfg.DefaultModel = "qwen3.6-plus"
	}

	return &Pool{
		queues:       make(map[string][]Entry),
		cfg:          cfg,
		createChatFn: createChatFn,
		getAccountsFn: getAccountsFn,
		shutdown:     make(chan struct{}),
	}
}

// Start begins the background refill loop.
func (p *Pool) Start(ctx context.Context) {
	p.wg.Add(1)
	go p.refillLoop(ctx)
	slog.InfoContext(ctx, "chat_id pool started",
		"target", p.cfg.TargetPerAccount,
		"ttl_seconds", p.cfg.TTL.Seconds(),
	)
}

// Stop gracefully shuts down the refill loop.
func (p *Pool) Stop() {
	close(p.shutdown)
	p.wg.Wait()
}

// Acquire gets a pre-warmed chat ID from the pool, or returns empty string if none available.
func (p *Pool) Acquire(email string) string {
	if email == "" {
		return ""
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	q := p.queues[email]
	now := time.Now()

	for len(q) > 0 {
		entry := q[0]
		q = q[1:]

		if now.Sub(entry.CreatedAt) < p.cfg.TTL {
			p.queues[email] = q
			slog.Debug("chat_id pool hit", "email", email, "chat_id", entry.ChatID)
			return entry.ChatID
		}
		// Expired, discard
		slog.Debug("chat_id expired, discarding", "email", email, "chat_id", entry.ChatID)
	}

	p.queues[email] = nil
	return ""
}

// Invalidate removes a specific bad chat ID from the pool.
func (p *Pool) Invalidate(email, chatID string) {
	if email == "" || chatID == "" {
		return
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	q := p.queues[email]
	filtered := make([]Entry, 0, len(q))
	for _, e := range q {
		if e.ChatID != chatID {
			filtered = append(filtered, e)
		}
	}
	removed := len(q) - len(filtered)
	p.queues[email] = filtered

	if removed > 0 {
		slog.Info("chat_id invalidated", "email", email, "chat_id", chatID)
	}
}

// FlushAccount removes all chat IDs for a specific account.
func (p *Pool) FlushAccount(email string) int {
	if email == "" {
		return 0
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	q := p.queues[email]
	n := len(q)
	p.queues[email] = nil

	if n > 0 {
		slog.Info("chat_id pool flushed", "email", email, "count", n)
	}
	return n
}

// Size returns the number of pre-warmed chat IDs for an account.
func (p *Pool) Size(email string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.queues[email])
}

// TotalSize returns the total number of pre-warmed chat IDs across all accounts.
func (p *Pool) TotalSize() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	total := 0
	for _, q := range p.queues {
		total += len(q)
	}
	return total
}

// UpdateConfig hot-reloads pool parameters.
func (p *Pool) UpdateConfig(target int, ttl time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if target > 0 {
		p.cfg.TargetPerAccount = target
	}
	if ttl >= 30*time.Second {
		p.cfg.TTL = ttl
	}
	slog.Info("chat_id pool config updated", "target", p.cfg.TargetPerAccount, "ttl_seconds", p.cfg.TTL.Seconds())
}

// refillLoop periodically tops up each account's chat ID queue.
func (p *Pool) refillLoop(ctx context.Context) {
	defer p.wg.Done()

	// Initial warmup
	time.Sleep(1 * time.Second)

	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-p.shutdown:
			return
		case <-ticker.C:
			p.refillOnce(ctx)
		}
	}
}

func (p *Pool) refillOnce(ctx context.Context) {
	accounts := p.getAccountsFn()
	if len(accounts) == 0 {
		return
	}

	for _, acc := range accounts {
		if !acc.Valid || acc.Token == "" {
			continue
		}

		p.mu.Lock()
		deficit := p.cfg.TargetPerAccount - len(p.queues[acc.Email])
		p.mu.Unlock()

		if deficit <= 0 {
			continue
		}

		// Only create one per refill cycle to avoid API pressure
		p.prewarmOne(ctx, acc)
	}
}

func (p *Pool) prewarmOne(ctx context.Context, acc AccountInfo) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	chatID, err := p.createChatFn(ctx, acc.Token, p.cfg.DefaultModel)
	if err != nil {
		slog.WarnContext(ctx, "chat_id prewarm failed",
			"email", acc.Email,
			"error", err,
		)
		return
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	q := p.queues[acc.Email]

	// Enforce hard cap: 2x target to prevent unbounded growth
	maxCap := p.cfg.TargetPerAccount * 2
	for len(q) >= maxCap {
		q = q[1:] // evict oldest
	}

	q = append(q, Entry{ChatID: chatID, CreatedAt: time.Now()})
	p.queues[acc.Email] = q

	slog.InfoContext(ctx, "chat_id prewarmed",
		"email", acc.Email,
		"chat_id", chatID,
		"pool_size", len(q),
	)
}

// ErrNoChatID is returned when no chat ID can be acquired.
var ErrNoChatID = fmt.Errorf("no chat ID available")