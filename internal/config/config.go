package config

import (
	"os"
	"strconv"
	"time"
)

// Config holds all runtime configuration, matching Python's .env settings.
type Config struct {
	// Service
	Port      int
	AdminKey  string
	LogLevel  string

	// Concurrency
	MaxInflightPerAccount int
	MaxRetries            int

	// Rate limiting
	AccountMinIntervalMs  int
	RequestJitterMinMs    int
	RequestJitterMaxMs    int
	RateLimitBaseCooldown int
	RateLimitMaxCooldown  int

	// Engine
	EngineMode string

	// Stream
	StreamKeepAliveInterval int

	// Data paths
	AccountsFile string
	UsersFile    string
	ConfigFile   string

	// Chat ID pool
	ChatIDPoolTarget int
	ChatIDPoolTTL    int // seconds

	// Prompt builder
	MaxPromptBytes int
}

// Load reads configuration from environment variables with sensible defaults.
func Load() *Config {
	return &Config{
		Port:                    getEnvInt("PORT", 8080),
		AdminKey:                getEnv("ADMIN_KEY", "change-me-now"),
		LogLevel:                getEnv("LOG_LEVEL", "INFO"),
		MaxInflightPerAccount:   getEnvInt("MAX_INFLIGHT", 1),
		MaxRetries:              getEnvInt("MAX_RETRIES", 3),
		AccountMinIntervalMs:    getEnvInt("ACCOUNT_MIN_INTERVAL_MS", 1200),
		RequestJitterMinMs:      getEnvInt("REQUEST_JITTER_MIN_MS", 120),
		RequestJitterMaxMs:      getEnvInt("REQUEST_JITTER_MAX_MS", 360),
		RateLimitBaseCooldown:   getEnvInt("RATE_LIMIT_BASE_COOLDOWN", 600),
		RateLimitMaxCooldown:    getEnvInt("RATE_LIMIT_MAX_COOLDOWN", 3600),
		EngineMode:              getEnv("ENGINE_MODE", "hybrid"),
		StreamKeepAliveInterval: getEnvInt("STREAM_KEEPALIVE_INTERVAL", 5),
		AccountsFile:            getEnv("ACCOUNTS_FILE", "data/accounts.json"),
		UsersFile:               getEnv("USERS_FILE", "data/users.json"),
		ConfigFile:              getEnv("CONFIG_FILE", "data/config.json"),
		ChatIDPoolTarget:        getEnvInt("CHAT_ID_POOL_TARGET", 5),
		ChatIDPoolTTL:           getEnvInt("CHAT_ID_POOL_TTL", 600),
		MaxPromptBytes:          getEnvInt("MAX_PROMPT_BYTES", 128*1024),
	}
}

// PoolConfig converts to the pool package's config type.
func (c *Config) PoolConfig() PoolConfig {
	return PoolConfig{
		MaxInflightPerAccount: c.MaxInflightPerAccount,
		MinInterval:           time.Duration(c.AccountMinIntervalMs) * time.Millisecond,
		JitterMin:             time.Duration(c.RequestJitterMinMs) * time.Millisecond,
		JitterMax:             time.Duration(c.RequestJitterMaxMs) * time.Millisecond,
		RateLimitBaseCooldown: time.Duration(c.RateLimitBaseCooldown) * time.Second,
		RateLimitMaxCooldown:  time.Duration(c.RateLimitMaxCooldown) * time.Second,
	}
}

// PoolConfig is used by the pool package.
type PoolConfig struct {
	MaxInflightPerAccount int
	MinInterval           time.Duration
	JitterMin             time.Duration
	JitterMax             time.Duration
	RateLimitBaseCooldown time.Duration
	RateLimitMaxCooldown  time.Duration
}

func getEnv(key, defaultVal string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return defaultVal
}

func getEnvInt(key string, defaultVal int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return defaultVal
}