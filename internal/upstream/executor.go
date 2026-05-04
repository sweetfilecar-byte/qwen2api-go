package upstream

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/laohuy/qwen2api-go/internal/chatid"
	"github.com/laohuy/qwen2api-go/internal/config"
	"github.com/laohuy/qwen2api-go/internal/pool"
)

// Executor manages the chat lifecycle: account acquisition → chat creation → streaming.
type Executor struct {
	client      *Client
	pool        *pool.Pool
	chatIDPool  *chatid.Pool
	cfg         *config.Config
}

// NewExecutor creates a streaming executor.
func NewExecutor(client *Client, p *pool.Pool, chatIDPool *chatid.Pool, cfg *config.Config) *Executor {
	return &Executor{
		client:     client,
		pool:       p,
		chatIDPool: chatIDPool,
		cfg:        cfg,
	}
}

// ChatStreamResult holds the result of a chat stream operation.
type ChatStreamResult struct {
	Account *pool.Account
	ChatID  string
	Events  <-chan StreamEvent
	Errors  <-chan error
}

// errorClassifier helps determine if an error is retryable.
type errorClass int

const (
	errTransient errorClass = iota // timeout, network — retry with same or different account
	errRateLimit                    // 429 — mark rate-limited, try different account
	errAuth                         // 401/403 — mark invalid, try different account
	errPermanent                    // anything else
)

func classifyError(err error) errorClass {
	if err == nil {
		return errTransient
	}
	msg := strings.ToLower(err.Error())

	if strings.Contains(msg, "429") || strings.Contains(msg, "too many") || strings.Contains(msg, "rate limit") {
		return errRateLimit
	}
	if strings.Contains(msg, "401") || strings.Contains(msg, "403") || strings.Contains(msg, "unauthorized") {
		return errAuth
	}
	if strings.Contains(msg, "timeout") || strings.Contains(msg, "timed out") || strings.Contains(msg, "deadline exceeded") {
		return errTransient
	}
	return errPermanent
}

// hasValidAccounts checks if there are any usable accounts remaining.
func (e *Executor) hasValidAccounts(exclude map[string]bool) bool {
	status := e.pool.Status()
	if exclude == nil || len(exclude) == 0 {
		return status.Valid > 0
	}
	// Simplified check — pool.Status doesn't support exclude filtering directly,
	// but AcquireWait will fail fast if no accounts available.
	return status.Valid > 0
}

// ChatStreamEventsWithRetry acquires an account, creates a chat, and streams events.
// It retries on transient errors with different accounts.
func (e *Executor) ChatStreamEventsWithRetry(ctx context.Context, model, content string, hasTools bool, files []map[string]any, fixedAccount *pool.Account, existingChatID string) (*ChatStreamResult, error) {
	exclude := make(map[string]bool)

	// Fixed account path — no retry across different accounts
	if fixedAccount != nil {
		return e.streamWithAccount(ctx, fixedAccount, model, content, existingChatID)
	}

	maxRetries := e.cfg.MaxRetries
	if hasTools {
		maxRetries = max(maxRetries, 4) // More retries for tool-calling
	}

	for attempt := 0; attempt < maxRetries; attempt++ {
		acc, err := e.pool.AcquireWait(ctx, 60*time.Second, exclude)
		if err != nil {
			return nil, fmt.Errorf("no available accounts after %d attempts: %w", attempt+1, err)
		}

		result, err := e.streamWithAccount(ctx, acc, model, content, "")
		if err == nil {
			return result, nil
		}

		// Handle error
		cls := classifyError(err)
		switch cls {
		case errRateLimit:
			e.pool.MarkRateLimited(acc, 0, err.Error())
			exclude[acc.Email] = true
		case errAuth:
			e.pool.MarkInvalid(acc, "auth_error", err.Error())
			exclude[acc.Email] = true
		default:
			exclude[acc.Email] = true
		}

		e.pool.Release(acc)

		// Early exit if no valid accounts left
		if !e.hasValidAccounts(exclude) {
			return nil, fmt.Errorf("all accounts exhausted after %d attempt(s): %w", attempt+1, err)
		}

		slog.WarnContext(ctx, "retrying with different account",
			"attempt", attempt+1,
			"max_retries", maxRetries,
			"error", err,
		)
	}

	return nil, fmt.Errorf("all %d attempts failed", maxRetries)
}

// streamWithAccount creates a chat and starts streaming with a specific account.
func (e *Executor) streamWithAccount(ctx context.Context, acc *pool.Account, model, content, existingChatID string) (*ChatStreamResult, error) {
	var chatID string
	var err error

	if existingChatID != "" {
		chatID = existingChatID
		slog.InfoContext(ctx, "reusing existing chat", "chat_id", chatID, "account", acc.Email)
	} else {
		// Try chat ID pool first
		if e.chatIDPool != nil {
			cached := e.chatIDPool.Acquire(acc.Email)
			if cached != "" {
				chatID = cached
				slog.InfoContext(ctx, "chat_id pool hit", "chat_id", chatID, "account", acc.Email)
			}
		}

		// Fallback to creating a new chat
		if chatID == "" {
			start := time.Now()
			chatID, err = e.client.CreateChat(ctx, acc.Token, model)
			if err != nil {
				return nil, fmt.Errorf("create chat: %w", err)
			}
			slog.InfoContext(ctx, "chat created",
				"chat_id", chatID,
				"account", acc.Email,
				"elapsed_ms", time.Since(start).Milliseconds(),
			)
		}
	}

	// Build payload
	payload := ChatPayload{
		Messages: []ChatMessage{
			{Role: "user", Content: content},
		},
	}

	events, errs := e.client.Stream(ctx, acc.Token, chatID, payload)

	return &ChatStreamResult{
		Account: acc,
		ChatID:  chatID,
		Events:  events,
		Errors:  errs,
	}, nil
}