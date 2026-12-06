package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jpo/omarchy-icloud-sync/internal/config"
)

func TestConfigRoundTripAndValidation(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "new-config-dir", "config.toml")

	cfg := config.DefaultConfig()
	cfg.AppleID = "alice@icloud.com"
	cfg.PasswordRef = "op://Personal/Apple ID/password"
	cfg.LocalDir = filepath.Join(dir, "iCloud")
	cfg.IncludeFolders = []string{"/Documents/", "Notes"}
	cfg.ConflictPolicy = config.ConflictKeepBoth
	cfg.DeletePolicy = config.DeleteTrash

	saved, err := config.Save(cfg, cfgPath)
	if err != nil {
		t.Fatalf("Save failed: %v", err)
	}
	if saved != cfgPath {
		t.Fatalf("unexpected saved path: %s", saved)
	}

	loaded, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if loaded.AppleID != "alice@icloud.com" {
		t.Errorf("AppleID = %q", loaded.AppleID)
	}
	if loaded.PasswordRef != "op://Personal/Apple ID/password" {
		t.Errorf("PasswordRef = %q", loaded.PasswordRef)
	}
	if len(loaded.IncludeFolders) != 2 || loaded.IncludeFolders[0] != "Documents" || loaded.IncludeFolders[1] != "Notes" {
		t.Errorf("IncludeFolders = %v", loaded.IncludeFolders)
	}
	if fi, err := os.Stat(cfgPath); err == nil && fi.Mode().Perm() != 0o600 {
		t.Errorf("config.toml perm = %o, want 0600", fi.Mode().Perm())
	}
	if di, err := os.Stat(filepath.Dir(cfgPath)); err == nil && di.Mode().Perm() != 0o700 {
		t.Errorf("config dir perm = %o, want 0700", di.Mode().Perm())
	}
}

func TestConfigValidationRejectsBadValues(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*config.SyncConfig)
		want   string
	}{
		{
			name:   "plaintext password",
			mutate: func(c *config.SyncConfig) { c.PasswordRef = "secret123" },
			want:   "op://",
		},
		{
			name:   "control chars in password_ref",
			mutate: func(c *config.SyncConfig) { c.PasswordRef = "op://Vault/Item/pw\n--evil" },
			want:   "control characters",
		},
		{
			name:   "poll interval too small",
			mutate: func(c *config.SyncConfig) { c.PollIntervalSeconds = 10 },
			want:   "30 seconds",
		},
		{
			name:   "bad conflict policy",
			mutate: func(c *config.SyncConfig) { c.ConflictPolicy = "overwrite" },
			want:   "conflict_policy",
		},
		{
			name:   "bad delete policy",
			mutate: func(c *config.SyncConfig) { c.DeletePolicy = "archive" },
			want:   "delete_policy",
		},
		{
			name:   "bad scan workers",
			mutate: func(c *config.SyncConfig) { c.ScanWorkers = 99 },
			want:   "scan_workers",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.DefaultConfig()
			tc.mutate(&cfg)
			err := cfg.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected error containing %q, got %v", tc.want, err)
			}
		})
	}
}

func TestConfigSavePreservesExistingCustomDirPermissions(t *testing.T) {
	customDir := filepath.Join(t.TempDir(), "shared-parent")
	if err := os.MkdirAll(customDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(customDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(customDir, "custom.toml")
	cfg := config.DefaultConfig()
	cfg.AppleID = "alice@icloud.com"
	if _, err := config.Save(cfg, cfgPath); err != nil {
		t.Fatal(err)
	}
	dirInfo, err := os.Stat(customDir)
	if err != nil {
		t.Fatal(err)
	}
	if perm := dirInfo.Mode().Perm(); perm != 0o755 {
		t.Fatalf("custom parent dir perm changed to %o, want 0755", perm)
	}
	fileInfo, err := os.Stat(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if perm := fileInfo.Mode().Perm(); perm != 0o600 {
		t.Fatalf("config file perm = %o, want 0600", perm)
	}
}
