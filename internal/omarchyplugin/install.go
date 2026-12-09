package omarchyplugin

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	omarchyicloudsync "github.com/jpo/omarchy-icloud-sync"
)

const PluginID = omarchyicloudsync.PluginID

// DefaultPluginsDir returns ~/.config/omarchy/plugins (respecting XDG_CONFIG_HOME).
func DefaultPluginsDir() string {
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		home, _ := os.UserHomeDir()
		base = filepath.Join(home, ".config")
	}
	return filepath.Join(base, "omarchy", "plugins")
}

// DefaultPluginDir returns the default installation path for io.github.jpo.icloud-sync.
func DefaultPluginDir() string {
	return filepath.Join(DefaultPluginsDir(), PluginID)
}

// Install writes the embedded Omarchy shell plugin files into destDir (or DefaultPluginDir if empty).
// If destDir is a git-managed checkout (installed via `omarchy plugin add`), Install refuses to overwrite
// unless force is true.
func Install(destDir string, force bool) (string, error) {
	if destDir == "" {
		destDir = DefaultPluginDir()
	}

	if !force {
		if _, err := os.Stat(filepath.Join(destDir, ".git")); err == nil {
			return "", fmt.Errorf(
				"plugin directory %s is git-managed (likely installed via 'omarchy plugin add'); run 'omarchy plugin update %s' or pass --force",
				destDir, PluginID,
			)
		}
	}

	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return "", err
	}

	err := fs.WalkDir(omarchyicloudsync.PluginFS, ".", func(rel string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if rel == "." {
			return nil
		}
		target := filepath.Join(destDir, filepath.FromSlash(rel))
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		data, err := fs.ReadFile(omarchyicloudsync.PluginFS, rel)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		mode := os.FileMode(0o644)
		if strings.HasSuffix(rel, ".sh") {
			mode = 0o755
		}
		return os.WriteFile(target, data, mode)
	})
	if err != nil {
		return "", err
	}
	return destDir, nil
}

// Uninstall removes the installed plugin directory at destDir (or DefaultPluginDir if empty).
func Uninstall(destDir string) (bool, error) {
	if destDir == "" {
		destDir = DefaultPluginDir()
	}
	if _, err := os.Stat(destDir); errors.Is(err, os.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	if err := os.RemoveAll(destDir); err != nil {
		return false, err
	}
	return true, nil
}

// RescanShellPlugins asks a running omarchy-shell to rescan its plugin directory.
func RescanShellPlugins() {
	if _, err := exec.LookPath("omarchy-shell"); err != nil {
		return
	}
	_ = exec.Command("omarchy-shell", "shell", "rescanPlugins").Run()
}

// PutOnBar places the plugin onto the Omarchy bar in the requested section (default "right").
func PutOnBar(section string) error {
	if section == "" {
		section = "right"
	}
	if _, err := exec.LookPath("omarchy"); err != nil {
		return errors.New("omarchy CLI not found in PATH")
	}
	cmd := exec.Command("omarchy", "bar", "put", PluginID, "--section", section)
	var errBuf bytes.Buffer
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errBuf.String())
		if msg != "" {
			return fmt.Errorf("omarchy bar put failed: %s", msg)
		}
		return err
	}
	return nil
}
