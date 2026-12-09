package cli

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/jpo/omarchy-icloud-sync/internal/config"
	"github.com/jpo/omarchy-icloud-sync/internal/icloud"
	"github.com/jpo/omarchy-icloud-sync/internal/systemd"
)

func resetSetupHooks(t *testing.T) {
	t.Helper()
	origAvail := opAvailableFn
	origRead := opReadPasswordFn
	origTest := opTestSecretRefFn
	origSearch := opSearchAppleFn
	origResolve := opResolveRefFn
	origSession := hasCachedSessionFn
	origState := serviceStateFn
	origInstall := serviceInstallFn
	origSignal := serviceSignalFn
	origAction := serviceActionFn
	origLogin := setupLoginFn
	t.Cleanup(func() {
		opAvailableFn = origAvail
		opReadPasswordFn = origRead
		opTestSecretRefFn = origTest
		opSearchAppleFn = origSearch
		opResolveRefFn = origResolve
		hasCachedSessionFn = origSession
		serviceStateFn = origState
		serviceInstallFn = origInstall
		serviceSignalFn = origSignal
		serviceActionFn = origAction
		setupLoginFn = origLogin
	})
}

func TestSetupWizardWith1PasswordPickerAndDaemonInstall(t *testing.T) {
	resetSetupHooks(t)
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))

	opAvailableFn = func() bool { return true }
	opSearchAppleFn = func(_ context.Context, appleID string) ([]icloud.OnePasswordItem, error) {
		if appleID != "alice@icloud.com" {
			t.Fatalf("unexpected appleID passed to search: %q", appleID)
		}
		return []icloud.OnePasswordItem{
			{ID: "item-alice", Title: "icloud.com", VaultID: "v1", VaultName: "Personal", Username: "alice@icloud.com"},
			{ID: "item-other", Title: "icloud.com", VaultID: "v1", VaultName: "Personal", Username: "other@icloud.com"},
		}, nil
	}
	opResolveRefFn = func(_ context.Context, item icloud.OnePasswordItem) (string, error) {
		return "op://Personal/" + item.ID + "/password", nil
	}
	opTestSecretRefFn = func(_ context.Context, ref string) error {
		if ref != "op://Personal/item-alice/password" {
			return errors.New("unexpected ref")
		}
		return nil
	}
	hasCachedSessionFn = func() bool { return false }

	loginCalled := false
	setupLoginFn = func(_ *cobra.Command, cfg config.SyncConfig, _ *bufio.Reader, _, _ bool) error {
		loginCalled = true
		if cfg.AppleID != "alice@icloud.com" || cfg.PasswordRef != "op://Personal/item-alice/password" {
			t.Fatalf("unexpected cfg passed to login: %+v", cfg)
		}
		return nil
	}

	serviceStateFn = func() string { return "not-installed" }
	installCalled := false
	serviceInstallFn = func(enable bool, _ string) (string, error) {
		installCalled = true
		if !enable {
			t.Fatal("expected enable=true on service install")
		}
		return filepath.Join(tmp, "icloud-sync.service"), nil
	}

	// Input sequence:
	// 1. Apple ID: alice@icloud.com
	// 2. Local folder: <custom dir>
	// 3. Customize advanced? (blank -> N)
	// 4. Password option: 1 (auto-find in 1Password)
	// 5. Select item: 1 (first ranked match)
	// 6. Enable background sync? (blank -> Y)
	localDir := filepath.Join(tmp, "iCloud")
	input := strings.Join([]string{
		"alice@icloud.com",
		localDir,
		"",
		"1",
		"1",
		"",
	}, "\n") + "\n"

	var out bytes.Buffer
	cmd := NewRootCmd()
	cmd.SetIn(strings.NewReader(input))
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"setup"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("setup failed: %v\noutput:\n%s", err, out.String())
	}
	if !loginCalled {
		t.Fatal("expected setup to run login step")
	}
	if !installCalled {
		t.Fatal("expected setup to install and start systemd service")
	}

	cfg, err := config.Load("")
	if err != nil {
		t.Fatalf("failed to load saved config: %v", err)
	}
	if cfg.AppleID != "alice@icloud.com" {
		t.Fatalf("unexpected apple_id: %q", cfg.AppleID)
	}
	if cfg.PasswordRef != "op://Personal/item-alice/password" {
		t.Fatalf("unexpected password_ref: %q", cfg.PasswordRef)
	}
	if cfg.LocalDir != localDir {
		t.Fatalf("unexpected local_dir: %q", cfg.LocalDir)
	}
	if !strings.Contains(out.String(), "All set!") {
		t.Fatalf("expected completion summary, got:\n%s", out.String())
	}
}

func TestSetupWizardFallsBackWhen1PasswordNotLinked(t *testing.T) {
	resetSetupHooks(t)
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))

	opAvailableFn = func() bool { return true }
	opSearchAppleFn = func(_ context.Context, _ string) ([]icloud.OnePasswordItem, error) {
		return nil, errors.New("[ERROR] no account found for filter")
	}
	hasCachedSessionFn = func() bool { return false }
	setupLoginFn = func(_ *cobra.Command, cfg config.SyncConfig, _ *bufio.Reader, _, _ bool) error {
		if cfg.PasswordRef != "" {
			t.Fatalf("expected blank password_ref after manual fallback, got %q", cfg.PasswordRef)
		}
		return nil
	}
	serviceStateFn = func() string { return "active" }
	serviceSignalFn = func() bool { return true }
	restarted := false
	serviceActionFn = func(action string) systemd.CmdResult {
		if action == "restart" {
			restarted = true
		}
		return systemd.CmdResult{ExitCode: 0}
	}

	// 1. Apple ID
	// 2. Local dir (default)
	// 3. Advanced? N
	// 4. Password source: 1 (1Password) -> fails -> "m" (back) -> "2" (type manually)
	input := strings.Join([]string{
		"alice@icloud.com",
		"",
		"n",
		"1",
		"m",
		"2",
	}, "\n") + "\n"

	var out bytes.Buffer
	cmd := NewRootCmd()
	cmd.SetIn(strings.NewReader(input))
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"setup"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("setup failed: %v\noutput:\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "Integrate with 1Password CLI") {
		t.Fatalf("expected 1Password CLI integration guidance in output:\n%s", out.String())
	}
	if !restarted {
		t.Fatal("expected active daemon to be restarted after creating new config")
	}
}

func TestServiceStartAutoInstallsWhenMissing(t *testing.T) {
	resetSetupHooks(t)
	serviceStateFn = func() string { return "not-installed" }
	installed := false
	serviceInstallFn = func(enable bool, _ string) (string, error) {
		installed = true
		if !enable {
			t.Fatal("expected enable=true")
		}
		return "/tmp/icloud-sync.service", nil
	}
	serviceActionFn = func(action string) systemd.CmdResult {
		t.Fatalf("did not expect ServiceAction(%q) when unit is not installed", action)
		return systemd.CmdResult{}
	}

	var out bytes.Buffer
	cmd := NewRootCmd()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"service", "start"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("service start failed: %v", err)
	}
	if !installed {
		t.Fatal("expected service start to auto-install missing unit")
	}
	if !strings.Contains(out.String(), "Installed and started") {
		t.Fatalf("unexpected output: %q", out.String())
	}
}

func TestPerformLoginOffersManualFallbackWhen1PasswordFails(t *testing.T) {
	resetSetupHooks(t)
	opReadPasswordFn = func(_ context.Context, _ string) (string, error) {
		return "", errors.New("[ERROR] no account found for filter")
	}

	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	cmd.SetOut(&out)
	// User declines manual fallback ("n") so test doesn't hit Apple's live endpoint.
	cmd.SetIn(strings.NewReader("n\n"))

	cfg := config.DefaultConfig()
	cfg.AppleID = "alice@icloud.com"
	cfg.PasswordRef = "op://Personal/Apple ID/password"

	err := performLogin(cmd, cfg, false, false, false, false)
	if err == nil {
		t.Fatal("expected error when user declines manual fallback")
	}
	if !strings.Contains(out.String(), "Integrate with 1Password CLI") {
		t.Fatalf("expected helpful 1Password diagnosis, got:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "Enter your Apple ID password manually instead?") {
		t.Fatalf("expected manual password fallback prompt, got:\n%s", out.String())
	}
}

func TestSetupWizardReauthPassesRefreshAndAppleIDChangeForcesFreshLogin(t *testing.T) {
	resetSetupHooks(t)
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))

	existing := config.DefaultConfig()
	existing.AppleID = "alice@icloud.com"
	existing.LocalDir = filepath.Join(tmp, "iCloud")
	if _, err := config.Save(existing, ""); err != nil {
		t.Fatal(err)
	}

	opAvailableFn = func() bool { return false }
	hasCachedSessionFn = func() bool { return true }
	serviceStateFn = func() string { return "active" }
	signaled := false
	serviceSignalFn = func() bool { signaled = true; return true }
	restarted := false
	serviceActionFn = func(action string) systemd.CmdResult {
		if action == "restart" {
			restarted = true
		}
		return systemd.CmdResult{ExitCode: 0}
	}

	var gotRefresh bool
	loginCalls := 0
	setupLoginFn = func(_ *cobra.Command, _ config.SyncConfig, _ *bufio.Reader, refresh, _ bool) error {
		loginCalls++
		gotRefresh = refresh
		return nil
	}

	// Case 1: Same Apple ID and unchanged config -> refresh=true on "y", signal only (no restart).
	input := strings.Join([]string{
		"",  // keep alice@icloud.com
		"",  // keep local dir
		"n", // no advanced
		"y", // sign in again anyway
	}, "\n") + "\n"
	var out bytes.Buffer
	cmd := NewRootCmd()
	cmd.SetIn(strings.NewReader(input))
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"setup"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("setup failed: %v\n%s", err, out.String())
	}
	if loginCalls != 1 || !gotRefresh {
		t.Fatalf("expected 1 fresh login call (refresh=true), got calls=%d refresh=%v", loginCalls, gotRefresh)
	}
	if !signaled || restarted {
		t.Fatalf("expected unchanged config to signal active daemon without restarting; signaled=%v restarted=%v", signaled, restarted)
	}

	// Case 2: Different Apple ID -> must force fresh login AND restart active daemon.
	loginCalls = 0
	gotRefresh = false
	signaled = false
	restarted = false
	input2 := strings.Join([]string{
		"bob@icloud.com", // changed Apple ID
		"",               // keep local dir
		"n",              // no advanced
	}, "\n") + "\n"
	out.Reset()
	cmd = NewRootCmd()
	cmd.SetIn(strings.NewReader(input2))
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"setup"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("setup failed on apple_id change: %v\n%s", err, out.String())
	}
	if loginCalls != 1 || !gotRefresh {
		t.Fatalf("expected forced fresh login on apple_id change, got calls=%d refresh=%v", loginCalls, gotRefresh)
	}
	if !restarted {
		t.Fatal("expected active daemon to restart when Apple ID changed")
	}
}

func TestSetupWizardPassesCustomConfigPathToInstalledDaemon(t *testing.T) {
	resetSetupHooks(t)
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))

	customCfg := filepath.Join(tmp, "custom dir", "my-config.toml")
	opAvailableFn = func() bool { return false }
	hasCachedSessionFn = func() bool { return false }
	setupLoginFn = func(_ *cobra.Command, _ config.SyncConfig, _ *bufio.Reader, _, _ bool) error { return nil }
	serviceStateFn = func() string { return "not-installed" }

	var gotExecStart string
	serviceInstallFn = func(enable bool, execStart string) (string, error) {
		if !enable {
			t.Fatal("expected enable=true")
		}
		gotExecStart = execStart
		return filepath.Join(tmp, "icloud-sync.service"), nil
	}

	input := strings.Join([]string{
		"alice@icloud.com",
		filepath.Join(tmp, "iCloud"),
		"n",
		"y",
	}, "\n") + "\n"

	var out bytes.Buffer
	cmd := NewRootCmd()
	cmd.SetIn(strings.NewReader(input))
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"setup", "--config", customCfg})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("setup --config failed: %v\n%s", err, out.String())
	}
	if !strings.Contains(gotExecStart, "--config ") || !strings.Contains(gotExecStart, customCfg) {
		t.Fatalf("expected ExecStart to include custom --config path %q, got %q", customCfg, gotExecStart)
	}
}

func TestSetupWizardExitsOnEOF(t *testing.T) {
	resetSetupHooks(t)
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))

	var out bytes.Buffer
	cmd := NewRootCmd()
	cmd.SetIn(strings.NewReader(""))
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"setup"})

	err := cmd.Execute()
	if !errors.Is(err, io.EOF) {
		t.Fatalf("expected io.EOF on closed stdin, got %v", err)
	}
}

func TestServiceInstallPreservesAndOverridesCustomConfig(t *testing.T) {
	resetSetupHooks(t)
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "config"))

	unitPath := systemd.GetUnitPath()
	if err := os.MkdirAll(filepath.Dir(unitPath), 0o755); err != nil {
		t.Fatal(err)
	}
	existingUnit := systemd.RenderUnitFile(`/old/bin/icloud-sync daemon --config "/custom/my config.toml"`)
	if err := os.WriteFile(unitPath, []byte(existingUnit), 0o644); err != nil {
		t.Fatal(err)
	}

	var gotEnable bool
	var gotExecStart string
	serviceInstallFn = func(enable bool, execStart string) (string, error) {
		gotEnable = enable
		gotExecStart = execStart
		return unitPath, nil
	}

	// 1. Default `service install --enable` preserves existing --config while replacing old binary.
	var out bytes.Buffer
	cmd := NewRootCmd()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"service", "install", "--enable"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("service install --enable failed: %v", err)
	}
	if !gotEnable {
		t.Fatal("expected enable=true")
	}
	if !strings.HasSuffix(gotExecStart, ` daemon --config "/custom/my config.toml"`) {
		t.Fatalf("expected preserved custom config in ExecStart, got %q", gotExecStart)
	}
	if strings.HasPrefix(gotExecStart, "/old/bin/icloud-sync") {
		t.Fatalf("expected old binary to be replaced, got %q", gotExecStart)
	}

	// 2. Inactive branch `service install --enable=false` also preserves existing --config.
	out.Reset()
	cmd = NewRootCmd()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"service", "install", "--enable=false"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("service install --enable=false failed: %v", err)
	}
	if gotEnable {
		t.Fatal("expected enable=false")
	}
	if !strings.HasSuffix(gotExecStart, ` daemon --config "/custom/my config.toml"`) {
		t.Fatalf("expected preserved custom config with --enable=false, got %q", gotExecStart)
	}

	// 3. Explicit --config overrides the existing unit's config path.
	overrideCfg := filepath.Join(tmp, "other.toml")
	out.Reset()
	cmd = NewRootCmd()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"service", "install", "--config", overrideCfg})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("service install --config failed: %v", err)
	}
	if !strings.HasSuffix(gotExecStart, " daemon --config "+overrideCfg) {
		t.Fatalf("expected overridden config %q in ExecStart, got %q", overrideCfg, gotExecStart)
	}

	// 4. Explicit --config="" clears the custom config back to default.
	out.Reset()
	cmd = NewRootCmd()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"service", "install", "--config", ""})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("service install --config '' failed: %v", err)
	}
	if strings.Contains(gotExecStart, "--config") {
		t.Fatalf("expected --config to be cleared when explicitly empty, got %q", gotExecStart)
	}
}
