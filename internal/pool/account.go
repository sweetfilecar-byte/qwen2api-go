package pool

import "time"

// Account represents an upstream Qwen account with rate limiting and concurrency state.
type Account struct {
	Email    string `json:"email"`
	Password string `json:"password"`
	Token    string `json:"token"`
	Cookies  string `json:"cookies"`
	Username string `json:"username"`

	// Runtime state (not persisted directly, rebuilt from JSON)
	Valid              bool      `json:"-"`
	ActivationPending  bool      `json:"activation_pending"`
	StatusCode         string    `json:"status_code"`
	LastError          string    `json:"last_error"`
	LastUsed           time.Time `json:"-"`
	Inflight           int32     `json:"-"` // atomic access
	RateLimitedUntil   time.Time `json:"-"`
	Healing            bool      `json:"-"`
	LastRequestStart   time.Time `json:"last_request_started"`
	LastRequestFinish  time.Time `json:"last_request_finished"`
	ConsecutiveFailures int      `json:"consecutive_failures"`
	RateLimitStrikes   int       `json:"rate_limit_strikes"`
}

// IsRateLimited returns true if the account is currently cooling down.
func (a *Account) IsRateLimited() bool {
	return a.RateLimitedUntil.After(time.Now())
}

// IsAvailable returns true if the account can be used for requests.
func (a *Account) IsAvailable() bool {
	return a.Valid && !a.IsRateLimited()
}

// NextAvailableAt returns the earliest time this account can accept a new request.
func (a *Account) NextAvailableAt(minInterval time.Duration) time.Time {
	earliest := a.LastRequestStart.Add(minInterval)
	if a.RateLimitedUntil.After(earliest) {
		return a.RateLimitedUntil
	}
	return earliest
}

// StatusCode returns a computed status string for the admin UI.
func (a *Account) StatusCodeStr() string {
	if a.ActivationPending {
		return "pending_activation"
	}
	if a.IsRateLimited() {
		return "rate_limited"
	}
	if a.Valid {
		return "valid"
	}
	switch a.StatusCode {
	case "banned":
		return "banned"
	case "auth_error":
		return "auth_error"
	}
	if a.StatusCode != "" {
		return a.StatusCode
	}
	return "invalid"
}

// StatusText returns the Chinese display name for the account status.
func (a *Account) StatusText() string {
	switch a.StatusCodeStr() {
	case "valid":
		return "正常"
	case "pending_activation":
		return "待激活"
	case "rate_limited":
		return "限流"
	case "banned":
		return "封禁"
	case "auth_error":
		return "鉴权失败"
	case "invalid":
		return "失效"
	default:
		return "未知"
	}
}
