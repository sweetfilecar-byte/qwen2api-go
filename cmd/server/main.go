package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/laohuy/qwen2api-go/internal/api"
	"github.com/laohuy/qwen2api-go/internal/chatid"
	"github.com/laohuy/qwen2api-go/internal/config"
	"github.com/laohuy/qwen2api-go/internal/pool"
	"github.com/laohuy/qwen2api-go/internal/upstream"
)

func main() {
	// Parse flags
	configPath := flag.String("config", ".env", "path to .env config file")
	flag.Parse()

	// Load config
	if err := loadEnvFile(*configPath); err != nil {
		slog.Warn("failed to load .env file, using defaults", "path", *configPath, "error", err)
	}
	cfg := config.Load()

	// Setup structured logging
	setupLogging(cfg.LogLevel)

	slog.Info("qwen2api-go starting",
		"version", "2.0.0-go",
		"port", cfg.Port,
		"log_level", cfg.LogLevel,
		"engine_mode", cfg.EngineMode,
	)

	// Create account pool
	poolCfg := pool.Config{
		MaxInflightPerAccount: cfg.MaxInflightPerAccount,
		MinInterval:           time.Duration(cfg.AccountMinIntervalMs) * time.Millisecond,
		JitterMin:             time.Duration(cfg.RequestJitterMinMs) * time.Millisecond,
		JitterMax:             time.Duration(cfg.RequestJitterMaxMs) * time.Millisecond,
		RateLimitBaseCooldown: time.Duration(cfg.RateLimitBaseCooldown) * time.Second,
		RateLimitMaxCooldown:  time.Duration(cfg.RateLimitMaxCooldown) * time.Second,
	}

	p := pool.NewPool(cfg.AccountsFile, poolCfg)

	ctx := context.Background()
	if err := p.Load(ctx); err != nil {
		slog.Error("failed to load account pool", "error", err)
		os.Exit(1)
	}

	// Create upstream HTTP client
	upClient := upstream.NewClient()

	// Create Chat ID warmup pool
	chatPool := chatid.New(
		chatid.Config{
			TargetPerAccount: cfg.ChatIDPoolTarget,
			TTL:              time.Duration(cfg.ChatIDPoolTTL) * time.Second,
			DefaultModel:     "qwen3.6-plus",
		},
		func(ctx context.Context, token, model string) (string, error) {
			return upClient.CreateChat(ctx, token, model)
		},
		func() []chatid.AccountInfo {
			status := p.Status()
			_ = status
			// Convert pool accounts to minimal AccountInfo
			var infos []chatid.AccountInfo
			// Note: Pool doesn't expose accounts directly for encapsulation.
			// For full implementation, add a ListAccounts() method to pool.Pool.
			return infos
		},
	)
	chatPool.Start(ctx)
	defer chatPool.Stop()

	// Create executor
	executor := upstream.NewExecutor(upClient, p, chatPool, cfg)

	// Create and start HTTP server
	server := api.NewServer(p, upClient, executor, cfg)

	// Graceful shutdown
	go func() {
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
		sig := <-sigCh
		slog.Info("received signal, shutting down", "signal", sig)

		shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		// Save pool state
		if err := p.Save(shutdownCtx); err != nil {
			slog.Error("failed to save pool state", "error", err)
		}

		slog.Info("shutdown complete")
		os.Exit(0)
	}()

	// Start server (blocks)
	addr := fmt.Sprintf(":%d", cfg.Port)
	if err := server.Run(addr); err != nil {
		slog.Error("server error", "error", err)
		os.Exit(1)
	}
}

func loadEnvFile(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}

	lines := strings.Split(string(data), "\n")
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.SplitN(line, "=", 2)
		if len(parts) != 2 {
			continue
		}
		key := strings.TrimSpace(parts[0])
		value := strings.TrimSpace(parts[1])
		// Remove surrounding quotes
		value = strings.Trim(value, `"'`)
		if os.Getenv(key) == "" {
			os.Setenv(key, value)
		}
	}
	return nil
}

func setupLogging(level string) {
	var slogLevel slog.Level
	switch level {
	case "DEBUG":
		slogLevel = slog.LevelDebug
	case "INFO":
		slogLevel = slog.LevelInfo
	case "WARN":
		slogLevel = slog.LevelWarn
	case "ERROR":
		slogLevel = slog.LevelError
	default:
		slogLevel = slog.LevelInfo
	}

	handler := slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: slogLevel,
	})
	slog.SetDefault(slog.New(handler))
}

