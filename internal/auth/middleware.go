package auth

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"github.com/laohuy/qwen2api-go/internal/store"
)

// APIKeyAuth validates API keys from requests.
type APIKeyAuth struct {
	store  *store.JSONStore
	mu     sync.RWMutex
	keys   map[string]bool // in-memory cache for fast lookup
}

// NewAPIKeyAuth creates an API key authenticator.
func NewAPIKeyAuth(s *store.JSONStore) *APIKeyAuth {
	return &APIKeyAuth{
		store: s,
		keys:  make(map[string]bool),
	}
}

// Load reads API keys from the JSON store into memory.
func (a *APIKeyAuth) Load() error {
	var users store.Users
	if err := a.store.Read(&users); err != nil {
		return err
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	a.keys = make(map[string]bool, len(users.Keys))
	for _, key := range users.Keys {
		if key != "" {
			a.keys[key] = true
		}
	}

	return nil
}

// Validate checks if the given API key is valid.
func (a *APIKeyAuth) Validate(key string) bool {
	if key == "" {
		return false
	}

	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.keys[key]
}

// ExtractAPIKey extracts the API key from an HTTP request.
// Supports: Authorization: Bearer <key>, x-api-key: <key>, anthropic x-api-key
func ExtractAPIKey(r *http.Request) string {
	// Bearer token
	if auth := r.Header.Get("Authorization"); len(auth) > 7 && strings.EqualFold(auth[:7], "Bearer ") {
		return auth[7:]
	}
	// x-api-key header (OpenAI compatible)
	if key := r.Header.Get("x-api-key"); key != "" {
		return key
	}
	// Anthropic x-api-key
	if key := r.Header.Get("x-api-key"); key != "" {
		return key
	}
	return ""
}

// Middleware returns an HTTP middleware that validates API keys.
func (a *APIKeyAuth) Middleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			key := ExtractAPIKey(r)
			if key == "" {
				writeAuthError(w, "missing API key")
				return
			}
			if !a.Validate(key) {
				writeAuthError(w, "invalid API key")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// RateLimiter implements token-bucket rate limiting per API key.
type RateLimiter struct {
	mu       sync.Mutex
	limiters map[string]*rateLimiterEntry
	rate     rate.Limit
	burst    int
}

type rateLimiterEntry struct {
	limiter  *rate.Limiter
	lastUsed time.Time
}

// NewRateLimiter creates a per-key rate limiter.
// rps: requests per second allowed per key
// burst: maximum burst size
func NewRateLimiter(rps float64, burst int) *RateLimiter {
	rl := &RateLimiter{
		limiters: make(map[string]*rateLimiterEntry),
		rate:     rate.Limit(rps),
		burst:    burst,
	}

	// Background cleanup of stale entries every 5 minutes
	go rl.cleanupLoop(5 * time.Minute)

	return rl
}

// Allow checks if a request from the given API key is allowed.
func (rl *RateLimiter) Allow(key string) bool {
	rl.mu.Lock()
	entry, ok := rl.limiters[key]
	if !ok {
		entry = &rateLimiterEntry{
			limiter:  rate.NewLimiter(rl.rate, rl.burst),
			lastUsed: time.Now(),
		}
		rl.limiters[key] = entry
	}
	entry.lastUsed = time.Now()
	rl.mu.Unlock()

	return entry.limiter.Allow()
}

func (rl *RateLimiter) cleanupLoop(interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for range ticker.C {
		rl.cleanup(10 * time.Minute)
	}
}

func (rl *RateLimiter) cleanup(maxAge time.Duration) {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	cutoff := time.Now().Add(-maxAge)
	for key, entry := range rl.limiters {
		if entry.lastUsed.Before(cutoff) {
			delete(rl.limiters, key)
		}
	}
}

// RateLimitMiddleware returns an HTTP middleware that rate-limits per API key.
func (rl *RateLimiter) RateLimitMiddleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			key := ExtractAPIKey(r)
			if key == "" {
				key = r.RemoteAddr // fallback to IP
			}

			if !rl.Allow(key) {
				w.Header().Set("Retry-After", "1")
				writeError(w, http.StatusTooManyRequests, "rate limit exceeded")
				return
			}

			next.ServeHTTP(w, r)
		})
	}
}

// AdminAuth validates admin keys using constant-time comparison.
type AdminAuth struct {
	key string
}

// NewAdminAuth creates an admin authenticator.
func NewAdminAuth(key string) *AdminAuth {
	return &AdminAuth{key: key}
}

// Validate checks the admin key using constant-time comparison.
func (a *AdminAuth) Validate(key string) bool {
	return subtle.ConstantTimeCompare([]byte(a.key), []byte(key)) == 1
}

// ExtractAdminKey extracts the admin key from various sources.
func ExtractAdminKey(r *http.Request) string {
	// X-Admin-Key header
	if key := r.Header.Get("X-Admin-Key"); key != "" {
		return key
	}
	// Query parameter
	if key := r.URL.Query().Get("admin_key"); key != "" {
		return key
	}
	return ""
}

// AdminMiddleware returns middleware that validates admin keys.
func (a *AdminAuth) AdminMiddleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			key := ExtractAdminKey(r)
			if key == "" || !a.Validate(key) {
				writeAuthError(w, "invalid or missing admin key")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// writeAuthError writes a standard auth error response.
func writeAuthError(w http.ResponseWriter, msg string) {
	writeError(w, http.StatusUnauthorized, msg)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]string{
			"message": msg,
			"type":    "authentication_error",
		},
	})
}

// contextKey is used for storing auth info in request context.
type contextKey string

const APIKeyContextKey contextKey = "api_key"

// WithAPIKey stores the API key in the request context.
func WithAPIKey(ctx context.Context, key string) context.Context {
	return context.WithValue(ctx, APIKeyContextKey, key)
}

// GetAPIKey retrieves the API key from the request context.
func GetAPIKey(ctx context.Context) string {
	key, _ := ctx.Value(APIKeyContextKey).(string)
	return key
}
