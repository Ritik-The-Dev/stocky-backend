package config

import (
	"fmt"
	"os"
	"strconv"
	"time"
)

// Config holds all runtime configuration. Values are read from environment
// variables (optionally loaded from a local .env file at startup).
type Config struct {
	Port                 string
	GinMode              string
	DatabaseURL          string
	LogLevel             string
	LogFormat            string
	APIKey               string
	PriceRefreshInterval time.Duration
	PriceStaleAfter      time.Duration
	PriceProviderTimeout time.Duration
	PriceFailureRate     float64
}

// Load reads configuration from the environment, applying sensible defaults.
func Load() (Config, error) {
	cfg := Config{
		Port:                 envOr("PORT", "8080"),
		GinMode:              envOr("GIN_MODE", "release"),
		DatabaseURL:          envOr("DATABASE_URL", "postgres://postgres:postgres@localhost:5432/assignment?sslmode=disable"),
		LogLevel:             envOr("LOG_LEVEL", "info"),
		LogFormat:            envOr("LOG_FORMAT", "text"),
		APIKey:               os.Getenv("API_KEY"),
		PriceRefreshInterval: time.Hour,
		PriceStaleAfter:      2 * time.Hour,
		PriceProviderTimeout: 5 * time.Second,
	}

	var err error
	if v := os.Getenv("PRICE_REFRESH_INTERVAL"); v != "" {
		if cfg.PriceRefreshInterval, err = time.ParseDuration(v); err != nil {
			return Config{}, fmt.Errorf("PRICE_REFRESH_INTERVAL: %w", err)
		}
		if cfg.PriceRefreshInterval < time.Second {
			return Config{}, fmt.Errorf("PRICE_REFRESH_INTERVAL must be at least 1s")
		}
	}
	if v := os.Getenv("PRICE_STALE_AFTER"); v != "" {
		if cfg.PriceStaleAfter, err = time.ParseDuration(v); err != nil {
			return Config{}, fmt.Errorf("PRICE_STALE_AFTER: %w", err)
		}
		if cfg.PriceStaleAfter <= 0 {
			return Config{}, fmt.Errorf("PRICE_STALE_AFTER must be positive")
		}
	}
	if v := os.Getenv("PRICE_PROVIDER_TIMEOUT"); v != "" {
		if cfg.PriceProviderTimeout, err = time.ParseDuration(v); err != nil {
			return Config{}, fmt.Errorf("PRICE_PROVIDER_TIMEOUT: %w", err)
		}
		if cfg.PriceProviderTimeout <= 0 {
			return Config{}, fmt.Errorf("PRICE_PROVIDER_TIMEOUT must be positive")
		}
	}
	if v := os.Getenv("PRICE_FAILURE_RATE"); v != "" {
		rate, parseErr := strconv.ParseFloat(v, 64)
		if parseErr != nil || rate < 0 || rate > 1 {
			return Config{}, fmt.Errorf("PRICE_FAILURE_RATE must be a number between 0 and 1")
		}
		cfg.PriceFailureRate = rate
	}

	return cfg, nil
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
