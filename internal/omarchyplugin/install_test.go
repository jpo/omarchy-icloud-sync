package omarchyplugin_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jpo/omarchy-icloud-sync/internal/omarchyplugin"
)

func TestInstallAndUninstallPlugin(t *testing.T) {
	tmp := t.TempDir()
	dest := filepath.Join(tmp, omarchyplugin.PluginID)

	installed, err := omarchyplugin.Install(dest, false)
	if err != nil {
		t.Fatalf("Install failed: %v", err)
	}
	if installed != dest {
		t.Fatalf("expected %q, got %q", dest, installed)
	}

	expectedFiles := []string{
		"manifest.json",
		filepath.Join("plugin", "Panel.qml"),
		filepath.Join("plugin", "Service.qml"),
		filepath.Join("plugin", "Model.js"),
		filepath.Join("plugin", "bootstrap.sh"),
		filepath.Join("plugin", "i18n", "en.json"),
	}
	for _, rel := range expectedFiles {
		full := filepath.Join(dest, rel)
		info, err := os.Stat(full)
		if err != nil {
			t.Fatalf("expected installed file %s: %v", rel, err)
		}
		if info.Size() == 0 {
			t.Fatalf("installed file %s is empty", rel)
		}
	}

	// Ensure test file is not embedded/installed.
	if _, err := os.Stat(filepath.Join(dest, "plugin", "Model.test.mjs")); !os.IsNotExist(err) {
		t.Fatalf("expected Model.test.mjs not to be installed")
	}

	// Refuse overwriting a git-managed install unless --force is set.
	if err := os.MkdirAll(filepath.Join(dest, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := omarchyplugin.Install(dest, false); err == nil || !strings.Contains(err.Error(), "git-managed") {
		t.Fatalf("expected git-managed refusal, got %v", err)
	}
	if _, err := omarchyplugin.Install(dest, true); err != nil {
		t.Fatalf("expected force install to succeed: %v", err)
	}

	existed, err := omarchyplugin.Uninstall(dest)
	if err != nil {
		t.Fatalf("Uninstall failed: %v", err)
	}
	if !existed {
		t.Fatal("expected Uninstall to report existed=true")
	}
	if _, err := os.Stat(dest); !os.IsNotExist(err) {
		t.Fatalf("expected %s to be removed", dest)
	}
	existed, err = omarchyplugin.Uninstall(dest)
	if err != nil || existed {
		t.Fatalf("expected second Uninstall to report existed=false, err=nil; got existed=%v err=%v", existed, err)
	}
}
