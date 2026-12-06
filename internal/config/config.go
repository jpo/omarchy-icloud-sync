package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
)

const AppName = "icloud-sync"

type ConflictPolicy string

const (
	ConflictKeepBoth     ConflictPolicy = "keep-both"
	ConflictPreferLocal  ConflictPolicy = "prefer-local"
	ConflictPreferRemote ConflictPolicy = "prefer-remote"
)

type DeletePolicy string

const (
	DeleteTrash  DeletePolicy = "trash"
	DeleteHard   DeletePolicy = "delete"
	DeleteIgnore DeletePolicy = "ignore"
)

var ValidConflictPolicies = []ConflictPolicy{
	ConflictKeepBoth,
	ConflictPreferLocal,
	ConflictPreferRemote,
}

var ValidDeletePolicies = []DeletePolicy{
	DeleteTrash,
	DeleteHard,
	DeleteIgnore,
}

var DefaultIgnorePatterns = []string{
	".DS_Store",
	"Thumbs.db",
	"desktop.ini",
	"*.swp",
	"*.swo",
	"*~",
	".git/**",
	"node_modules/**",
	".venv/**",
	"venv/**",
	"__pycache__/**",
	"*.pyc",
	".icloud-sync-*",
	".icloudignore",
}

func homeDir() string {
	h, err := os.UserHomeDir()
	if err != nil {
		return "."
	}
	return h
}

// ExpandPath expands a leading ~ to the user's home directory.
func ExpandPath(p string) string {
	if p == "" {
		return ""
	}
	if p == "~" {
		return homeDir()
	}
	if strings.HasPrefix(p, "~/") {
		return filepath.Join(homeDir(), p[2:])
	}
	return p
}

// GetConfigDir returns ~/.config/icloud-sync (respecting XDG_CONFIG_HOME).
func GetConfigDir() string {
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		base = filepath.Join(homeDir(), ".config")
	}
	return filepath.Join(base, AppName)
}

// GetStateDir returns ~/.local/state/icloud-sync (respecting XDG_STATE_HOME).
func GetStateDir() string {
	base := os.Getenv("XDG_STATE_HOME")
	if base == "" {
		base = filepath.Join(homeDir(), ".local", "state")
	}
	return filepath.Join(base, AppName)
}

// GetConfigPath returns the default config.toml path.
func GetConfigPath() string {
	return filepath.Join(GetConfigDir(), "config.toml")
}

// GetStateDBPath returns the default SQLite state database path.
func GetStateDBPath() string {
	return filepath.Join(GetStateDir(), "state.db")
}

// GetSessionDir returns the directory where cached iCloud sessions are stored.
func GetSessionDir() string {
	return filepath.Join(GetStateDir(), "session")
}

// GetLockPath returns the path to the sync lock file.
func GetLockPath() string {
	return filepath.Join(GetStateDir(), "sync.lock")
}

// GetStatusPath returns the path to the reactive live status JSON file.
func GetStatusPath() string {
	return filepath.Join(GetStateDir(), "status.json")
}

// EnsurePrivateDir creates a directory with 0700 permissions and tightens its mode to 0700.
func EnsurePrivateDir(path string) (string, error) {
	if err := os.MkdirAll(path, 0o700); err != nil {
		return "", err
	}
	_ = os.Chmod(path, 0o700)
	return path, nil
}

// EnsureDirForPrivateFile ensures dir exists without altering permissions on an already-existing
// custom parent directory. Newly created directories and appDefaultDir receive 0700 permissions.
func EnsureDirForPrivateFile(dir, appDefaultDir string) error {
	cleanDir := filepath.Clean(dir)
	if appDefaultDir != "" && cleanDir == filepath.Clean(appDefaultDir) {
		_, err := EnsurePrivateDir(cleanDir)
		return err
	}
	if _, err := os.Stat(cleanDir); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(cleanDir, 0o700); err != nil {
			return err
		}
		_ = os.Chmod(cleanDir, 0o700)
		return nil
	} else if err != nil {
		return err
	}
	return nil
}

// SyncConfig holds user configuration for icloud-sync.
type SyncConfig struct {
	AppleID              string         `toml:"apple_id"`
	PasswordRef          string         `toml:"password_ref"`
	LocalDir             string         `toml:"local_dir"`
	PollIntervalSeconds  int            `toml:"poll_interval_seconds"`
	DebounceSeconds      int            `toml:"debounce_seconds"`
	ConflictPolicy       ConflictPolicy `toml:"conflict_policy"`
	DeletePolicy         DeletePolicy   `toml:"delete_policy"`
	IncludeFolders       []string       `toml:"include_folders"`
	IgnorePatterns       []string       `toml:"ignore_patterns"`
	MaxFileSizeMB        int            `toml:"max_file_size_mb"`
	ScanWorkers          int            `toml:"scan_workers"`
	ScanBatchSize        int            `toml:"scan_batch_size"`
	TransferWorkers      int            `toml:"transfer_workers"`
	NotifyOnAuthRequired bool           `toml:"notify_on_auth_required"`
	NotifyOnConflict     bool           `toml:"notify_on_conflict"`
	NotifyOnError        bool           `toml:"notify_on_error"`
	ChinaMainland        bool           `toml:"china_mainland"`
}

// DefaultConfig returns a SyncConfig populated with safe defaults.
func DefaultConfig() SyncConfig {
	return SyncConfig{
		LocalDir:             filepath.Join(homeDir(), "iCloud"),
		PollIntervalSeconds:  300,
		DebounceSeconds:      5,
		ConflictPolicy:       ConflictKeepBoth,
		DeletePolicy:         DeleteTrash,
		IncludeFolders:       []string{},
		IgnorePatterns:       slices.Clone(DefaultIgnorePatterns),
		MaxFileSizeMB:        512,
		ScanWorkers:          4,
		ScanBatchSize:        12,
		TransferWorkers:      4,
		NotifyOnAuthRequired: true,
		NotifyOnConflict:     true,
		NotifyOnError:        true,
		ChinaMainland:        false,
	}
}

// Normalize cleans string fields, expands LocalDir, and strips leading/trailing slashes from IncludeFolders.
func (c *SyncConfig) Normalize() {
	c.AppleID = strings.TrimSpace(c.AppleID)
	c.PasswordRef = strings.TrimSpace(c.PasswordRef)
	if c.LocalDir == "" {
		c.LocalDir = filepath.Join(homeDir(), "iCloud")
	} else {
		c.LocalDir = ExpandPath(c.LocalDir)
	}
	cleaned := make([]string, 0, len(c.IncludeFolders))
	for _, f := range c.IncludeFolders {
		f = strings.Trim(strings.TrimSpace(f), "/")
		if f != "" {
			cleaned = append(cleaned, f)
		}
	}
	c.IncludeFolders = cleaned
	if c.IgnorePatterns == nil {
		c.IgnorePatterns = []string{}
	}
}

// Validate checks configuration invariants and returns a descriptive error on invalid values.
func (c *SyncConfig) Validate() error {
	if c.PasswordRef != "" {
		if !strings.HasPrefix(c.PasswordRef, "op://") {
			return errors.New("password_ref must be a 1Password secret reference starting with 'op://' (never store a plaintext password in config.toml)")
		}
		for _, r := range c.PasswordRef {
			if r < 0x20 || r == 0x7f {
				return errors.New("password_ref contains invalid control characters")
			}
		}
	}
	if c.PollIntervalSeconds < 30 {
		return errors.New("poll_interval_seconds must be at least 30 seconds to avoid rate limits")
	}
	if c.DebounceSeconds < 1 {
		return errors.New("debounce_seconds must be at least 1 second")
	}
	if !slices.Contains(ValidConflictPolicies, c.ConflictPolicy) {
		return fmt.Errorf("invalid conflict_policy %q; expected one of %v", c.ConflictPolicy, ValidConflictPolicies)
	}
	if !slices.Contains(ValidDeletePolicies, c.DeletePolicy) {
		return fmt.Errorf("invalid delete_policy %q; expected one of %v", c.DeletePolicy, ValidDeletePolicies)
	}
	if c.MaxFileSizeMB < 0 {
		return errors.New("max_file_size_mb must be >= 0 (0 means unlimited)")
	}
	if c.ScanWorkers < 1 || c.ScanWorkers > 16 {
		return errors.New("scan_workers must be between 1 and 16")
	}
	if c.ScanBatchSize < 1 || c.ScanBatchSize > 50 {
		return errors.New("scan_batch_size must be between 1 and 50")
	}
	if c.TransferWorkers < 1 || c.TransferWorkers > 16 {
		return errors.New("transfer_workers must be between 1 and 16")
	}
	return nil
}

// MaxFileSizeBytes returns the max file size in bytes, or nil when unlimited.
func (c *SyncConfig) MaxFileSizeBytes() *int64 {
	if c.MaxFileSizeMB <= 0 {
		return nil
	}
	v := int64(c.MaxFileSizeMB) * 1024 * 1024
	return &v
}

// Load reads and validates a SyncConfig from TOML. If path is empty, uses GetConfigPath().
func Load(path string) (SyncConfig, error) {
	if path == "" {
		path = GetConfigPath()
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return SyncConfig{}, fmt.Errorf("configuration not found at %s. Run 'icloud-sync init' first: %w", path, os.ErrNotExist)
		}
		return SyncConfig{}, err
	}
	cfg := DefaultConfig()
	if _, err := toml.Decode(string(data), &cfg); err != nil {
		return SyncConfig{}, fmt.Errorf("failed to parse config %s: %w", path, err)
	}
	cfg.Normalize()
	if err := cfg.Validate(); err != nil {
		return SyncConfig{}, err
	}
	return cfg, nil
}

// Save validates and atomically writes SyncConfig to TOML with 0600 permissions inside a 0700 directory.
func Save(cfg SyncConfig, path string) (string, error) {
	cfg.Normalize()
	if err := cfg.Validate(); err != nil {
		return "", err
	}
	if path == "" {
		path = GetConfigPath()
	}
	dir := filepath.Dir(path)
	if err := EnsureDirForPrivateFile(dir, GetConfigDir()); err != nil {
		return "", err
	}
	var buf bytes.Buffer
	enc := toml.NewEncoder(&buf)
	if err := enc.Encode(cfg); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(dir, ".config.toml.tmp-*")
	if err != nil {
		return "", err
	}
	tmpPath := tmp.Name()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return "", err
	}
	if _, err := tmp.Write(buf.Bytes()); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return "", err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return "", err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return "", err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return "", err
	}
	_ = os.Chmod(path, 0o600)
	return path, nil
}
