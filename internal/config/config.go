// Package config loads runtime configuration from environment variables.
package config

import (
	"fmt"
	"math"
	"os"
	"strconv"
	"time"
)

// Config holds all runtime configuration for the server.
type Config struct {
	// Port the HTTP server listens on.
	Port string

	// PublicBaseURL is the externally visible base URL used to build
	// self-referencing links (RSS enclosures, pagination, search UI).
	PublicBaseURL string

	// DatabaseURL is the Postgres connection string for the analytics
	// request log.
	DatabaseURL string

	// FeedCacheTTL is how long a rendered feed page is served from the
	// PostgreSQL head page before a background refresh, before jitter.
	FeedCacheTTL time.Duration

	// RadioFranceRateLimit caps outbound calls to the Radio France API, in
	// requests per second, with no burst allowance.
	RadioFranceRateLimit float64
}

// Load reads configuration from environment variables, applying defaults
// where sensible and returning an error if a required variable is missing.
func Load() (Config, error) {
	baseURL := os.Getenv("PUBLIC_BASE_URL")
	if baseURL == "" {
		return Config{}, fmt.Errorf("PUBLIC_BASE_URL environment variable is required")
	}

	databaseURL := os.Getenv("DATABASE_URL")
	if databaseURL == "" {
		return Config{}, fmt.Errorf("DATABASE_URL environment variable is required")
	}

	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}

	feedCacheTTL, err := durationEnv("FEED_CACHE_TTL", time.Hour)
	if err != nil {
		return Config{}, err
	}
	radioFranceRateLimit, err := floatEnv("RADIOFRANCE_API_RATE_LIMIT", 10)
	if err != nil {
		return Config{}, err
	}

	if feedCacheTTL <= 0 || radioFranceRateLimit <= 0 || math.IsNaN(radioFranceRateLimit) || math.IsInf(radioFranceRateLimit, 0) {
		return Config{}, fmt.Errorf("cache TTL and RF rate limit must be positive and finite")
	}
	return Config{
		Port:                 port,
		PublicBaseURL:        baseURL,
		DatabaseURL:          databaseURL,
		FeedCacheTTL:         feedCacheTTL,
		RadioFranceRateLimit: radioFranceRateLimit,
	}, nil
}

// durationEnv reads name as a time.Duration (e.g. "1h", "15s"), returning
// def if the variable is unset.
func durationEnv(name string, def time.Duration) (time.Duration, error) {
	raw := os.Getenv(name)
	if raw == "" {
		return def, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("%s: invalid duration %q: %w", name, raw, err)
	}
	return d, nil
}

// intEnv reads name as an int, returning def if the variable is unset.
func intEnv(name string, def int) (int, error) {
	raw := os.Getenv(name)
	if raw == "" {
		return def, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("%s: invalid integer %q: %w", name, raw, err)
	}
	return n, nil
}

// floatEnv reads name as a float64, returning def if the variable is unset.
func floatEnv(name string, def float64) (float64, error) {
	raw := os.Getenv(name)
	if raw == "" {
		return def, nil
	}
	f, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return 0, fmt.Errorf("%s: invalid number %q: %w", name, raw, err)
	}
	return f, nil
}
