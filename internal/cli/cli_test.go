package cli_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jpo/omarchy-icloud-sync/internal/cli"
	"github.com/jpo/omarchy-icloud-sync/internal/config"
	"github.com/jpo/omarchy-icloud-sync/internal/models"
	"github.com/jpo/omarchy-icloud-sync/internal/state"
	"github.com/jpo/omarchy-icloud-sync/internal/statusfile"
	"github.com/jpo/omarchy-icloud-sync/internal/systemd"
)

func TestCLIVersionInitAndStatus(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))

	// version
	var out bytes.Buffer
	cmd := cli.NewRootCmd()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"version"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("version failed: %v", err)
	}
	if !strings.Contains(out.String(), "icloud-sync "+cli.Version) {
		t.Errorf("unexpected version output: %q", out.String())
	}

	// init non-interactive via flags
	out.Reset()
	cmd = cli.NewRootCmd()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{
		"init",
		"--apple-id", "bob@icloud.com",
		"--password-ref", "op://Personal/Apple ID/password",
		"--local-dir", filepath.Join(tmp, "iCloud"),
		"--conflict-policy", "keep-both",
		"--delete-policy", "trash",
		"--poll-interval", "300",
		"--include-folder", "Documents",
	})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("init failed: %v", err)
	}
	if !strings.Contains(out.String(), "Saved configuration to") {
		t.Errorf("unexpected init output: %q", out.String())
	}

	// status
	out.Reset()
	cmd = cli.NewRootCmd()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"status"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("status failed: %v", err)
	}
	if !strings.Contains(out.String(), "bob@icloud.com") {
		t.Errorf("expected Apple ID in status output:\n%s", out.String())
	}
}

func TestSystemdUnitRendering(t *testing.T) {
	unit := systemd.RenderUnitFile("/usr/local/bin/icloud-sync daemon")
	if !strings.Contains(unit, "ExecStart=/usr/local/bin/icloud-sync daemon") {
		t.Errorf("unexpected unit file:\n%s", unit)
	}
	if strings.Contains(unit, "PYTHONUNBUFFERED") {
		t.Errorf("did not expect Python env var in Go unit file:\n%s", unit)
	}
}

func TestInitDoesNotRecreateMissingTrackedLocalDir(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))

	st, err := state.Open(config.GetStateDBPath())
	if err != nil {
		t.Fatal(err)
	}
	remID := "file-1"
	if err := st.Upsert(state.SyncRecord{RelPath: "important.txt", ItemType: models.ItemTypeFile, RemoteID: &remID}); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()

	missingRoot := filepath.Join(tmp, "moved-aside-iCloud")
	var out bytes.Buffer
	cmd := cli.NewRootCmd()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{
		"init",
		"--apple-id", "bob@icloud.com",
		"--password-ref", "",
		"--local-dir", missingRoot,
		"--conflict-policy", "keep-both",
		"--delete-policy", "trash",
		"--poll-interval", "300",
		"--include-folder", "",
	})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("init failed: %v", err)
	}
	if _, statErr := os.Stat(missingRoot); !os.IsNotExist(statErr) {
		t.Fatalf("init recreated missing tracked local_dir: %v", statErr)
	}
}

func TestInitFailsClosedWhenStateDBUnreadable(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))

	dbPath := config.GetStateDBPath()
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		t.Fatal(err)
	}
	// Write corrupt non-SQLite bytes to state.db so state.Open fails.
	if err := os.WriteFile(dbPath, []byte("not-a-sqlite-database"), 0o600); err != nil {
		t.Fatal(err)
	}

	missingRoot := filepath.Join(tmp, "moved-aside-iCloud")
	var out bytes.Buffer
	cmd := cli.NewRootCmd()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{
		"init",
		"--apple-id", "bob@icloud.com",
		"--password-ref", "",
		"--local-dir", missingRoot,
		"--conflict-policy", "keep-both",
		"--delete-policy", "trash",
		"--poll-interval", "300",
		"--include-folder", "",
	})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("init failed: %v", err)
	}
	if _, statErr := os.Stat(missingRoot); !os.IsNotExist(statErr) {
		t.Fatalf("init recreated missing local_dir despite unreadable state.db: %v", statErr)
	}
}

func TestSyncCmdExposesRebindRootFlag(t *testing.T) {
	cmd := cli.NewRootCmd()
	syncCmd, _, err := cmd.Find([]string{"sync"})
	if err != nil {
		t.Fatalf("failed to find sync subcommand: %v", err)
	}
	if syncCmd.Flags().Lookup("rebind-root") == nil {
		t.Fatal("expected sync command to expose --rebind-root flag")
	}
}

func TestCLIStatusJSONAndActivityJSON(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))

	localDir := filepath.Join(tmp, "iCloud")
	if err := os.MkdirAll(localDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultConfig()
	cfg.AppleID = "alice@icloud.com"
	cfg.LocalDir = localDir
	if _, err := config.Save(cfg, ""); err != nil {
		t.Fatal(err)
	}

	st, err := state.Open(config.GetStateDBPath())
	if err != nil {
		t.Fatal(err)
	}
	sz := int64(4096)
	mtime := float64(1700000100)
	if err := st.Upsert(state.SyncRecord{
		RelPath:      "Documents/report.pdf",
		ItemType:     models.ItemTypeFile,
		LocalSize:    &sz,
		LocalMtime:   &mtime,
		LastSyncedAt: 1700000200,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordRun(state.SyncRunInfo{
		StartedAt:  1700000190,
		FinishedAt: 1700000200,
		Status:     "ok",
		Uploaded:   1,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordEvents([]state.SyncEvent{
		{OccurredAt: 1700000200, Action: "uploaded", RelPath: "Documents/report.pdf"},
	}); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()

	if err := statusfile.Write(config.GetStatusPath(), statusfile.LiveStatus{
		State:          "idle",
		AppleID:        cfg.AppleID,
		LocalDir:       localDir,
		TrackedFiles:   1,
		TrackedFolders: 0,
	}); err != nil {
		t.Fatal(err)
	}

	var statusBuf bytes.Buffer
	cmd := cli.NewRootCmd()
	cmd.SetOut(&statusBuf)
	cmd.SetArgs([]string{"status", "--json"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("status --json failed: %v", err)
	}

	var report cli.StatusReport
	if err := json.Unmarshal(statusBuf.Bytes(), &report); err != nil {
		t.Fatalf("unmarshal status --json failed: %v\n%s", err, statusBuf.String())
	}
	if !report.Configured || report.AppleID != "alice@icloud.com" || report.TrackedFiles != 1 {
		t.Fatalf("unexpected status report: %+v", report)
	}
	if report.Version != cli.Version {
		t.Fatalf("expected status version %q, got %q", cli.Version, report.Version)
	}
	if report.Live == nil || report.Live.State != "idle" {
		t.Fatalf("expected live status idle, got %+v", report.Live)
	}
	if len(report.RecentEvents) != 1 || report.RecentEvents[0].Action != "uploaded" {
		t.Fatalf("unexpected recent_events: %+v", report.RecentEvents)
	}
	if len(report.RecentFiles) != 1 || report.RecentFiles[0].Name != "report.pdf" || report.RecentFiles[0].Folder != "Documents" {
		t.Fatalf("unexpected recent_files: %+v", report.RecentFiles)
	}
	if report.RecentFiles[0].LocalPath != filepath.Join(localDir, "Documents", "report.pdf") {
		t.Fatalf("unexpected local_path: %q", report.RecentFiles[0].LocalPath)
	}

	var actBuf bytes.Buffer
	cmd = cli.NewRootCmd()
	cmd.SetOut(&actBuf)
	cmd.SetArgs([]string{"activity", "--json", "--limit", "10"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("activity --json failed: %v", err)
	}
	var act cli.ActivityReport
	if err := json.Unmarshal(actBuf.Bytes(), &act); err != nil {
		t.Fatalf("unmarshal activity --json failed: %v", err)
	}
	if len(act.RecentEvents) != 1 || len(act.RecentFiles) != 1 || len(act.RecentRuns) != 1 {
		t.Fatalf("unexpected activity report: %+v", act)
	}
}

func TestCLIPluginInstallAndUninstall(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "config"))
	target := filepath.Join(tmp, "config", "omarchy", "plugins", "io.github.jpo.icloud-sync")

	var out bytes.Buffer
	cmd := cli.NewRootCmd()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"plugin", "install", "--dir", target})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("plugin install failed: %v", err)
	}
	if !strings.Contains(out.String(), "io.github.jpo.icloud-sync") {
		t.Fatalf("unexpected plugin install output: %q", out.String())
	}
	if _, err := os.Stat(filepath.Join(target, "manifest.json")); err != nil {
		t.Fatalf("expected manifest.json in installed plugin dir: %v", err)
	}

	out.Reset()
	cmd = cli.NewRootCmd()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"plugin", "uninstall", "--dir", target})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("plugin uninstall failed: %v", err)
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("expected plugin dir to be removed")
	}
}
