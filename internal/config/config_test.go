package config

import (
	"testing"
	"time"
)

// clearEnv blanks every variable Load reads, so values exported from a developer's .env (the Makefile exports it into go test) cannot leak into the tests.
func clearEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{"ADDR", "DATABASE_URL", "GITHUB_TOKEN", "DEMO_ORG", "SYNC_INTERVAL", "SYNC_PROJECT_LIMIT", "JOBS_PER_PROJECT", "SYNC_MAX_PAGES", "SYNC_TIMEOUT", "ALLOW_PRIVATE_REPOS"} {
		t.Setenv(key, "")
	}
}

func TestLoadDefaults(t *testing.T) {
	clearEnv(t)
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.Addr != ":8099" {
		t.Errorf("Addr = %q, want :8099", cfg.Addr)
	}
	if cfg.SyncInterval != 5*time.Minute {
		t.Errorf("SyncInterval = %v, want 5m", cfg.SyncInterval)
	}
	if cfg.SyncProjectLimit != 6 || cfg.SyncMaxPages != 3 {
		t.Errorf("limits = (%d, %d), want (6, 3)", cfg.SyncProjectLimit, cfg.SyncMaxPages)
	}
	if cfg.DemoOrg != "yldm-tech" {
		t.Errorf("DemoOrg = %q, want yldm-tech", cfg.DemoOrg)
	}
	if cfg.AllowPrivateRepos {
		t.Error("AllowPrivateRepos = true by default, want private repositories kept out unless asked for")
	}
}

func TestLoadOverrides(t *testing.T) {
	clearEnv(t)
	t.Setenv("ADDR", ":9000")
	t.Setenv("SYNC_INTERVAL", "90s")
	t.Setenv("SYNC_PROJECT_LIMIT", "2")
	t.Setenv("SYNC_MAX_PAGES", "10")
	t.Setenv("SYNC_TIMEOUT", "5s")
	t.Setenv("DEMO_ORG", "example-org")
	t.Setenv("ALLOW_PRIVATE_REPOS", "true")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.Addr != ":9000" || cfg.SyncProjectLimit != 2 || cfg.SyncMaxPages != 10 {
		t.Errorf("unexpected config: %+v", cfg)
	}
	if cfg.SyncInterval != 90*time.Second || cfg.SyncTimeout != 5*time.Second {
		t.Errorf("unexpected durations: %+v", cfg)
	}
	if cfg.DemoOrg != "example-org" {
		t.Errorf("DemoOrg = %q, want example-org", cfg.DemoOrg)
	}
	if !cfg.AllowPrivateRepos {
		t.Error("AllowPrivateRepos = false, want true")
	}
}

func TestLoadRejectsInvalidValues(t *testing.T) {
	clearEnv(t)
	t.Setenv("SYNC_MAX_PAGES", "zero")
	if _, err := Load(); err == nil {
		t.Fatal("Load() error = nil, want parse error")
	}
	clearEnv(t)
	t.Setenv("ALLOW_PRIVATE_REPOS", "yes please")
	if _, err := Load(); err == nil {
		t.Fatal("Load() error = nil, want a non-boolean ALLOW_PRIVATE_REPOS refused rather than read as off")
	}
}
