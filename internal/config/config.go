// Package config loads runtime settings from the environment.
package config

import (
	"fmt"
	"os"
	"strconv"
	"time"
)

const (
	defaultAddr             = ":8099"
	defaultSyncInterval     = 5 * time.Minute
	defaultSyncProjectLimit = 6
	defaultSyncMaxPages     = 3
	defaultJobsPerProject   = 6
	defaultSyncTimeout      = 60 * time.Second
	defaultDemoOrg          = "yldm-tech"
)

// Config holds settings shared by the server and the sync command.
type Config struct {
	Addr             string
	DatabaseURL      string
	GitHubToken      string
	SyncInterval     time.Duration
	SyncProjectLimit int
	SyncMaxPages     int
	JobsPerProject   int
	SyncTimeout      time.Duration
	DemoOrg          string
	// AllowPrivateRepos stores and serves the org's private and internal repositories too. Everything stored is served by the page and the API without authentication, so it is only for an instance behind an access gate such as Cloudflare Access, with a token that can read those repositories.
	AllowPrivateRepos bool
}

// Load reads settings from the environment and applies defaults.
// It returns an error when a set value cannot be parsed.
func Load() (Config, error) {
	cfg := Config{
		Addr:        getenv("ADDR", defaultAddr),
		DatabaseURL: os.Getenv("DATABASE_URL"),
		GitHubToken: os.Getenv("GITHUB_TOKEN"),
		DemoOrg:     getenv("DEMO_ORG", defaultDemoOrg),
	}

	var err error
	if cfg.SyncInterval, err = durationEnv("SYNC_INTERVAL", defaultSyncInterval); err != nil {
		return Config{}, err
	}
	if cfg.SyncProjectLimit, err = intEnv("SYNC_PROJECT_LIMIT", defaultSyncProjectLimit); err != nil {
		return Config{}, err
	}
	if cfg.JobsPerProject, err = intEnv("JOBS_PER_PROJECT", defaultJobsPerProject); err != nil {
		return Config{}, err
	}
	if cfg.SyncMaxPages, err = intEnv("SYNC_MAX_PAGES", defaultSyncMaxPages); err != nil {
		return Config{}, err
	}
	if cfg.SyncTimeout, err = durationEnv("SYNC_TIMEOUT", defaultSyncTimeout); err != nil {
		return Config{}, err
	}
	if cfg.AllowPrivateRepos, err = boolEnv("ALLOW_PRIVATE_REPOS"); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func getenv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func intEnv(key string, fallback int) (int, error) {
	raw := os.Getenv(key)
	if raw == "" {
		return fallback, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("%s must be a positive integer, got %q", key, raw)
	}
	return n, nil
}

// boolEnv reads a flag that is off unless set. A value that is not a boolean is an error rather than off, so a typo cannot quietly change what the instance serves.
func boolEnv(key string) (bool, error) {
	raw := os.Getenv(key)
	if raw == "" {
		return false, nil
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		return false, fmt.Errorf("%s must be a boolean, got %q", key, raw)
	}
	return v, nil
}

func durationEnv(key string, fallback time.Duration) (time.Duration, error) {
	raw := os.Getenv(key)
	if raw == "" {
		return fallback, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("%s must be a positive duration, got %q", key, raw)
	}
	return d, nil
}
