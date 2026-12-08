// Package config loads runtime configuration from environment variables.
// All settings have sane defaults for the local docker-compose dev setup.
package config

import (
	"fmt"
	"os"
	"strconv"
)

// Config holds runtime settings for every datahub subcommand.
type Config struct {
	// DatabaseURL is the PostgreSQL DSN (pgx stdlib compatible).
	DatabaseURL string
	// Port the HTTP API listens on.
	Port int
	// RedisURL is optional; empty disables aggregate caching.
	RedisURL string
	// LogLevel: debug, info, warn, error.
	LogLevel string
}

// Load reads configuration from the environment.
func Load() (Config, error) {
	cfg := Config{
		DatabaseURL: envOr("DATABASE_URL", "postgresql://datahub:***@127.0.0.1:5432/datahub"),
		Port:        8000,
		RedisURL:    os.Getenv("REDIS_URL"),
		LogLevel:    envOr("LOG_LEVEL", "info"),
	}
	if v := os.Getenv("PORT"); v != "" {
		p, err := strconv.Atoi(v)
		if err != nil {
			return Config{}, fmt.Errorf("PORT: %w", err)
		}
		cfg.Port = p
	}
	return cfg, nil
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
