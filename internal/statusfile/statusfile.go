package statusfile

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/jpo/omarchy-icloud-sync/internal/config"
	"github.com/jpo/omarchy-icloud-sync/internal/state"
)

// LiveStatus represents the current reactive daemon/sync state written atomically to status.json.
type LiveStatus struct {
	UpdatedAt      float64            `json:"updated_at"`
	State          string             `json:"state"` // idle | syncing | auth_required | error | stopped
	Phase          string             `json:"phase,omitempty"`
	Progress       string             `json:"progress,omitempty"`
	PID            int                `json:"pid,omitempty"`
	AppleID        string             `json:"apple_id,omitempty"`
	LocalDir       string             `json:"local_dir,omitempty"`
	TrackedFiles   int                `json:"tracked_files"`
	TrackedFolders int                `json:"tracked_folders"`
	LastError      string             `json:"last_error,omitempty"`
	LastRun        *state.SyncRunInfo `json:"last_run,omitempty"`
}

// Write atomically writes status as 0600 JSON to path so file watchers observe complete updates.
func Write(path string, status LiveStatus) error {
	if path == "" {
		path = config.GetStatusPath()
	}
	if status.UpdatedAt == 0 {
		status.UpdatedAt = float64(time.Now().UnixNano()) / 1e9
	}
	if status.PID == 0 {
		status.PID = os.Getpid()
	}

	dir := filepath.Dir(path)
	if err := config.EnsureDirForPrivateFile(dir, config.GetStateDir()); err != nil {
		return err
	}

	data, err := json.MarshalIndent(status, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')

	tmp, err := os.CreateTemp(dir, ".status.json.tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// Read loads a LiveStatus JSON file, returning (nil, nil) if it does not exist.
func Read(path string) (*LiveStatus, error) {
	if path == "" {
		path = config.GetStatusPath()
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var status LiveStatus
	if err := json.Unmarshal(data, &status); err != nil {
		return nil, err
	}
	return &status, nil
}

// IsProcessAlive reports whether pid currently refers to a live OS process.
func IsProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// Normalize adjusts stale "syncing" status if the writer process is no longer alive.
func Normalize(s *LiveStatus) *LiveStatus {
	if s == nil {
		return nil
	}
	cp := *s
	if cp.State == "syncing" && cp.PID > 0 && !IsProcessAlive(cp.PID) {
		cp.State = "idle"
		cp.Phase = ""
		cp.Progress = ""
		if cp.LastRun != nil && cp.LastRun.Status == "auth_required" {
			cp.State = "auth_required"
		} else if cp.LastRun != nil && cp.LastRun.Status == "error" {
			cp.State = "error"
		}
	}
	return &cp
}
