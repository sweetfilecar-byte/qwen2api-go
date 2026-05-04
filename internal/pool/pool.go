package pool

import (
	"container/heap"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"math/rand"
	"os"
	"sync"
	"time"
)

// accountEntry wraps an Account with heap metadata for priority queue ordering.
type accountEntry struct {
	Account  *Account
	priority float64 // lower = higher priority to be picked
	index    int     // heap index
}

// accountHeap implements heap.Interface for O(log n) account selection.
type accountHeap []*accountEntry

func (h accountHeap) Len() int { return len(h) }

func (h accountHeap) Less(i, j int) bool { return h[i].priority < h[j].priority }

func (h accountHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].index = i
	h[j].index = j
}

func (h *accountHeap) Push(x any) {
	n := len(*h)
	item := x.(*accountEntry)
	item.index = n
	*h = append(*h, item)
}

func (h *accountHeap) Pop() any {
	old := *h
	n := len(old)
	item := old[n-1]
	old[n-1] = nil // avoid memory leak
	item.index = -1
	*h = old[0 : n-1]
	return item
}

// Config holds pool tuning parameters, matching the Python .env settings.
type Config struct {
	MaxInflightPerAccount int
	MinInterval           time.Duration
	JitterMin             time.Duration
	JitterMax             time.Duration
	RateLimitBaseCooldown time.Duration
	RateLimitMaxCooldown  time.Duration
}

// Pool manages a set of upstream Qwen accounts with 4-layer concurrency control.
//
// Architecture:
//   - Ready accounts live in a min-heap ordered by (inflight, last_used).
//   - Acquire is O(log n): peek best, pop, increment inflight, re-push if still under limit.
//   - Release returns account to heap, signals any waiter.
//   - Mutex protects ALL mutable state — no lock-free tricks, correctness first.
type Pool struct {
	mu    sync.Mutex
	ready accountHeap
	all   map[string]*accountEntry // email → entry

	// Concurrency control
	maxInflight   int
	globalMaxInflight int
	globalInUse      int

	// Waiters — when pool is exhausted, AcquireWait blocks here.
	// We use a broadcast channel pattern: every Release sends a pulse
	// to wake all waiters, who then re-check availability under lock.
	waiters chan struct{}

	// Config
	cfg Config

	// Persistence
	dbPath string
}

// NewPool creates an account pool with the given configuration.
func NewPool(dbPath string, cfg Config) *Pool {
	if cfg.MaxInflightPerAccount <= 0 {
		cfg.MaxInflightPerAccount = 1
	}
	if cfg.MinInterval <= 0 {
		cfg.MinInterval = 1200 * time.Millisecond
	}
	if cfg.RateLimitBaseCooldown <= 0 {
		cfg.RateLimitBaseCooldown = 600 * time.Second
	}
	if cfg.RateLimitMaxCooldown <= 0 {
		cfg.RateLimitMaxCooldown = 3600 * time.Second
	}

	return &Pool{
		all:     make(map[string]*accountEntry),
		waiters: make(chan struct{}, 1), // buffered so broadcast is non-blocking
		dbPath:  dbPath,
		cfg:     cfg,
	}
}

// Load reads accounts from the JSON file and rebuilds the heap.
func (p *Pool) Load(ctx context.Context) error {
	data, err := os.ReadFile(p.dbPath)
	if err != nil {
		if os.IsNotExist(err) {
			slog.WarnContext(ctx, "accounts file not found, starting with empty pool", "path", p.dbPath)
			return nil
		}
		return fmt.Errorf("read accounts file: %w", err)
	}

	var accounts []*Account
	if err := json.Unmarshal(data, &accounts); err != nil {
		return fmt.Errorf("parse accounts file: %w", err)
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	// Clear existing state
	p.ready = nil
	p.all = make(map[string]*accountEntry)

	for _, acc := range accounts {
		// Map status_code from file to runtime state
		switch acc.StatusCode {
		case "valid":
			acc.Valid = true
		case "pending_activation":
			acc.ActivationPending = true
		case "banned", "auth_error":
			acc.Valid = false
		case "rate_limited":
			acc.Valid = true // still valid, just cooling
		default:
			acc.Valid = !acc.ActivationPending
		}

		entry := &accountEntry{Account: acc}
		p.all[acc.Email] = entry

		if acc.IsAvailable() {
			entry.priority = p.computePriority(acc, time.Now())
			heap.Push(&p.ready, entry)
		}
	}

	// Reset concurrency limits based on available accounts
	p.resetConcurrencyLimits()

	slog.InfoContext(ctx, "account pool loaded",
		"total", len(accounts),
		"ready", p.ready.Len(),
		"max_inflight_per_account", p.cfg.MaxInflightPerAccount,
		"global_max_inflight", p.globalMaxInflight,
	)
	return nil
}

// Save persists account state to the JSON file atomically.
func (p *Pool) Save(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	var accounts []*Account
	for _, entry := range p.all {
		acc := entry.Account
		// Update persisted status code from runtime state
		acc.StatusCode = acc.StatusCodeStr()
		accounts = append(accounts, acc)
	}

	data, err := json.MarshalIndent(accounts, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal accounts: %w", err)
	}

	tmpPath := p.dbPath + ".tmp"
	if err := os.WriteFile(tmpPath, data, 0600); err != nil {
		return fmt.Errorf("write tmp file: %w", err)
	}
	if err := os.Rename(tmpPath, p.dbPath); err != nil {
		return fmt.Errorf("atomic rename: %w", err)
	}

	return nil
}

// Add inserts or updates an account in the pool.
func (p *Pool) Add(ctx context.Context, acc *Account) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	// Remove existing entry if present
	if existing, ok := p.all[acc.Email]; ok {
		heap.Remove(&p.ready, existing.index)
		delete(p.all, acc.Email)
	}

	entry := &accountEntry{Account: acc}
	p.all[acc.Email] = entry

	if acc.IsAvailable() {
		entry.priority = p.computePriority(acc, time.Now())
		heap.Push(&p.ready, entry)
	}

	p.resetConcurrencyLimits()
	return p.saveLocked(ctx)
}

// Remove deletes an account from the pool.
func (p *Pool) Remove(ctx context.Context, email string) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	if entry, ok := p.all[email]; ok {
		heap.Remove(&p.ready, entry.index)
		delete(p.all, email)
	}

	return p.saveLocked(ctx)
}

// saveLocked saves without acquiring the lock (caller must hold p.mu).
func (p *Pool) saveLocked(ctx context.Context) error {
	// Release lock temporarily for I/O to avoid blocking acquires.
	// Snapshot all accounts first.
	accounts := make([]*Account, 0, len(p.all))
	for _, entry := range p.all {
		acc := entry.Account
		acc.StatusCode = acc.StatusCodeStr()
		accounts = append(accounts, acc)
	}

	// Do I/O outside the lock
	p.mu.Unlock()
	err := p.writeAccounts(ctx, accounts)
	p.mu.Lock()
	return err
}

func (p *Pool) writeAccounts(ctx context.Context, accounts []*Account) error {
	data, err := json.MarshalIndent(accounts, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal accounts: %w", err)
	}
	tmp := p.dbPath + ".tmp"
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		return fmt.Errorf("write tmp: %w", err)
	}
	return os.Rename(tmp, p.dbPath)
}

// Acquire attempts to get the best available account immediately (non-blocking).
// Returns nil if no account is ready.
func (p *Pool) Acquire(ctx context.Context, exclude map[string]bool) (*Account, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	now := time.Now()

	for p.ready.Len() > 0 {
		best := p.ready[0] // peek

		acc := best.Account

		// Skip invalid / rate-limited accounts
		if !acc.Valid || acc.RateLimitedUntil.After(now) {
			heap.Pop(&p.ready)
			continue
		}

		// Skip excluded accounts
		if exclude != nil && exclude[acc.Email] {
			// Remove from ready set for this acquire call; will be re-added on Release
			heap.Pop(&p.ready)
			continue
		}

		// Check per-account concurrency limit
		if acc.Inflight >= int32(p.maxInflight) {
			// Account at capacity, skip for now
			return nil, nil
		}

		// Check minimum interval between requests
		if now.Before(acc.LastRequestStart.Add(p.cfg.MinInterval)) {
			return nil, nil
		}

		// Check global concurrency limit
		if p.globalMaxInflight > 0 && p.globalInUse >= p.globalMaxInflight {
			return nil, nil
		}

		// Acquired! Remove from heap, increment inflight, re-push if still available
		heap.Pop(&p.ready)
		acc.Inflight++
		acc.LastUsed = now
		acc.LastRequestStart = now.Add(p.jitter())
		p.globalInUse++

		// Re-push if account still has capacity
		if acc.Inflight < int32(p.maxInflight) {
			best.priority = p.computePriority(acc, now)
			heap.Push(&p.ready, best)
		}

		return acc, nil
	}

	return nil, nil
}

// AcquirePreferred tries to get a specific account first, falls back to any available.
func (p *Pool) AcquirePreferred(ctx context.Context, preferredEmail string, exclude map[string]bool) (*Account, error) {
	if preferredEmail == "" {
		return p.Acquire(ctx, exclude)
	}

	p.mu.Lock()
	now := time.Now()

	entry, ok := p.all[preferredEmail]
	if ok {
		acc := entry.Account
		if acc.IsAvailable() &&
			acc.Inflight < int32(p.maxInflight) &&
			!now.Before(acc.LastRequestStart.Add(p.cfg.MinInterval)) &&
			(exclude == nil || !exclude[acc.Email]) {

			if p.globalMaxInflight > 0 && p.globalInUse >= p.globalMaxInflight {
				p.mu.Unlock()
				return nil, nil
			}

			// Remove from heap if present
			if entry.index >= 0 && entry.index < p.ready.Len() && p.ready[entry.index] == entry {
				heap.Remove(&p.ready, entry.index)
			}

			acc.Inflight++
			acc.LastUsed = now
			acc.LastRequestStart = now.Add(p.jitter())
			p.globalInUse++

			p.mu.Unlock()
			return acc, nil
		}
	}
	p.mu.Unlock()

	// Fallback
	return p.Acquire(ctx, exclude)
}

// AcquireWait blocks until an account becomes available or ctx is cancelled.
func (p *Pool) AcquireWait(ctx context.Context, timeout time.Duration, exclude map[string]bool) (*Account, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	for {
		// Try immediate acquire first
		acc, err := p.Acquire(ctx, exclude)
		if err != nil {
			return nil, err
		}
		if acc != nil {
			return acc, nil
		}

		// Check if there are any candidate accounts at all
		p.mu.Lock()
		hasCandidates := false
		for _, entry := range p.all {
			if entry.Account.Valid && (exclude == nil || !exclude[entry.Account.Email]) {
				hasCandidates = true
				break
			}
		}
		p.mu.Unlock()

		if !hasCandidates {
			return nil, ErrNoAvailableAccount
		}

		// Wait for a signal or timeout
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-p.waiters:
			// A release happened; loop back and try again
			continue
		}
	}
}

// AcquireWaitPreferred blocks until the preferred account or any account is available.
func (p *Pool) AcquireWaitPreferred(ctx context.Context, preferredEmail string, timeout time.Duration, exclude map[string]bool) (*Account, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	for {
		acc, err := p.AcquirePreferred(ctx, preferredEmail, exclude)
		if err != nil {
			return nil, err
		}
		if acc != nil {
			return acc, nil
		}

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-p.waiters:
			continue
		}
	}
}

// Release returns an account to the pool. Must be called exactly once per Acquire.
func (p *Pool) Release(acc *Account) {
	if acc == nil || acc.Email == "" {
		return
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	acc.Inflight--
	if acc.Inflight < 0 {
		acc.Inflight = 0
	}
	acc.LastRequestFinish = time.Now()
	p.globalInUse--
	if p.globalInUse < 0 {
		p.globalInUse = 0
	}

	// Re-add to ready heap if available
	if acc.IsAvailable() && acc.Inflight < int32(p.maxInflight) {
		entry, ok := p.all[acc.Email]
		if ok {
			entry.priority = p.computePriority(acc, time.Now())
			heap.Push(&p.ready, entry)
		}
	}

	// Wake waiters (buffered channel, non-blocking broadcast)
	select {
	case p.waiters <- struct{}{}:
	default:
	}
}

// MarkInvalid flags an account as unusable.
func (p *Pool) MarkInvalid(acc *Account, reason, errorMsg string) {
	p.mu.Lock()
	defer p.mu.Unlock()

	acc.Valid = false
	acc.StatusCode = reason
	if errorMsg != "" {
		acc.LastError = errorMsg
	}
	acc.ConsecutiveFailures++
	if reason == "pending_activation" {
		acc.ActivationPending = true
	}

	slog.Warn("account marked invalid",
		"email", acc.Email,
		"status", reason,
		"consecutive_failures", acc.ConsecutiveFailures,
	)
}

// MarkSuccess records a successful request, resetting failure counters.
func (p *Pool) MarkSuccess(acc *Account) {
	p.mu.Lock()
	defer p.mu.Unlock()

	acc.ConsecutiveFailures = 0
	acc.RateLimitStrikes = 0
	if acc.StatusCode == "rate_limited" {
		acc.StatusCode = "valid"
	}
	if !acc.ActivationPending {
		acc.Valid = true
	}
}

// MarkRateLimited applies exponential backoff cooldown to an account.
func (p *Pool) MarkRateLimited(acc *Account, customCooldown time.Duration, errorMsg string) {
	p.mu.Lock()
	defer p.mu.Unlock()

	acc.RateLimitStrikes++

	base := p.cfg.RateLimitBaseCooldown
	if customCooldown > 0 {
		base = customCooldown
	}

	// Exponential backoff: base * 2^(strikes-1), capped at max
	backoff := base * time.Duration(int64(math.Pow(2, float64(max(0, acc.RateLimitStrikes-1)))))
	if backoff > p.cfg.RateLimitMaxCooldown {
		backoff = p.cfg.RateLimitMaxCooldown
	}
	// Add jitter to avoid thundering herd
	backoff += p.jitter()

	acc.RateLimitedUntil = time.Now().Add(backoff)
	acc.StatusCode = "rate_limited"
	if errorMsg != "" {
		acc.LastError = errorMsg
	}

	// Remove from ready heap
	if entry, ok := p.all[acc.Email]; ok && entry.index >= 0 {
		for i, e := range p.ready {
			if e == entry {
				heap.Remove(&p.ready, i)
				break
			}
		}
	}

	slog.Warn("account rate limited",
		"email", acc.Email,
		"cooldown_seconds", backoff.Seconds(),
		"strikes", acc.RateLimitStrikes,
	)
}

// Status returns a snapshot of pool statistics for the admin API.
func (p *Pool) Status() PoolStatus {
	p.mu.Lock()
	defer p.mu.Unlock()

	var s PoolStatus
	s.Total = len(p.all)

	for _, entry := range p.all {
		acc := entry.Account
		switch acc.StatusCodeStr() {
		case "valid":
			s.Valid++
		case "rate_limited":
			s.RateLimited++
		case "pending_activation":
			s.ActivationPending++
		case "banned":
			s.Banned++
		default:
			s.Invalid++
		}
		if acc.Inflight > 0 {
			s.InUse++
		}
	}

	s.GlobalInUse = p.globalInUse
	s.MaxInflightPerAccount = p.maxInflight
	s.GlobalMaxInflight = p.globalMaxInflight
	s.Waiting = len(p.waiters)

	return s
}

// PoolStatus is returned by Pool.Status().
type PoolStatus struct {
	Total                int `json:"total"`
	Valid                int `json:"valid"`
	RateLimited          int `json:"rate_limited"`
	Invalid              int `json:"invalid"`
	ActivationPending    int `json:"activation_pending"`
	Banned               int `json:"banned"`
	InUse                int `json:"in_use"`
	GlobalInUse          int `json:"global_in_use"`
	MaxInflightPerAccount int `json:"max_inflight_per_account"`
	GlobalMaxInflight    int `json:"global_max_inflight"`
	Waiting              int `json:"waiting"`
}

// computePriority calculates the heap priority for an account.
// Lower values = higher priority. Accounts with fewer inflight and older last use are preferred.
func (p *Pool) computePriority(acc *Account, now time.Time) float64 {
	// Primary sort: inflight count (fewer = better)
	// Secondary sort: last used time (older = better)
	inflightWeight := float64(acc.Inflight) * 1000000
	ageWeight := now.Sub(acc.LastUsed).Seconds()
	return inflightWeight - ageWeight
}

func (p *Pool) jitter() time.Duration {
	jitterMin := p.cfg.JitterMin
	jitterMax := p.cfg.JitterMax
	if jitterMin <= 0 {
		jitterMin = 120 * time.Millisecond
	}
	if jitterMax <= jitterMin {
		jitterMax = jitterMin * 3
	}
	delta := jitterMax - jitterMin
	return jitterMin + time.Duration(rand.Int63n(int64(delta)))
}

func (p *Pool) resetConcurrencyLimits() {
	available := 0
	for _, entry := range p.all {
		if entry.Account.IsAvailable() {
			available++
		}
	}
	p.maxInflight = p.cfg.MaxInflightPerAccount
	p.globalMaxInflight = available * p.maxInflight

	slog.Info("concurrency limits reset",
		"available_accounts", available,
		"max_inflight_per_account", p.maxInflight,
		"global_max_inflight", p.globalMaxInflight,
	)
}

// Errors
var (
	ErrNoAvailableAccount = fmt.Errorf("no available accounts in pool")
)
