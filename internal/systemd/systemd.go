package systemd

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

const ServiceName = "icloud-sync.service"

// GetUserUnitDir returns ~/.config/systemd/user (respecting XDG_CONFIG_HOME).
func GetUserUnitDir() string {
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		home, _ := os.UserHomeDir()
		base = filepath.Join(home, ".config")
	}
	return filepath.Join(base, "systemd", "user")
}

// GetUnitPath returns the full path to the installed systemd user unit.
func GetUnitPath() string {
	return filepath.Join(GetUserUnitDir(), ServiceName)
}

func formatSystemdBinary(bin string) string {
	// Escape systemd specifier '%' as '%%' and quote if whitespace or quotes are present.
	escaped := strings.ReplaceAll(bin, "%", "%%")
	escaped = strings.ReplaceAll(escaped, "\\", "\\\\")
	if strings.ContainsAny(escaped, " \t\"'") {
		escaped = strings.ReplaceAll(escaped, "\"", "\\\"")
		return `"` + escaped + `"`
	}
	return escaped
}

// ResolveExecStart determines the best ExecStart command for the systemd user service.
// It prefers the currently executing icloud-sync binary so a user-local binary
// (e.g. ~/.local/bin/icloud-sync) is not shadowed by an older copy earlier on PATH.
func ResolveExecStart() string {
	if exe, err := os.Executable(); err == nil && exe != "" {
		if resolved, rErr := filepath.EvalSymlinks(exe); rErr == nil && resolved != "" {
			exe = resolved
		}
		if filepath.Base(exe) == "icloud-sync" {
			return formatSystemdBinary(exe) + " daemon"
		}
	}
	if bin, err := exec.LookPath("icloud-sync"); err == nil {
		return formatSystemdBinary(bin) + " daemon"
	}
	if exe, err := os.Executable(); err == nil && exe != "" {
		return formatSystemdBinary(exe) + " daemon"
	}
	return "icloud-sync daemon"
}

// ResolveExecStartWithConfig builds an ExecStart command targeting a custom config path.
func ResolveExecStartWithConfig(configPath string) string {
	base := ResolveExecStart()
	trimmed := strings.TrimSpace(configPath)
	if trimmed == "" {
		return base
	}
	if abs, err := filepath.Abs(trimmed); err == nil && abs != "" {
		trimmed = abs
	}
	return base + " --config " + formatSystemdBinary(trimmed)
}

// RenderUnitFile renders the systemd --user unit file content.
func RenderUnitFile(execStart string) string {
	cmd := execStart
	if cmd == "" {
		cmd = ResolveExecStart()
	}
	// Prevent unit-directive injection via embedded newlines/control characters.
	cmd = strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' || r == 0 {
			return ' '
		}
		return r
	}, strings.TrimSpace(cmd))
	return fmt.Sprintf(`[Unit]
Description=iCloud Drive Two-Way Sync Daemon
After=network-online.target graphical-session.target
Wants=network-online.target

[Service]
Type=simple
ExecStart=%s
Restart=on-failure
RestartSec=30
UMask=0077
NoNewPrivileges=yes
RestrictSUIDSGID=yes

[Install]
WantedBy=default.target
`, cmd)
}

// CmdResult captures stdout, stderr, and exit code from a systemctl invocation.
type CmdResult struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

func runSystemctl(args ...string) (CmdResult, error) {
	cmd := exec.Command("systemctl", append([]string{"--user"}, args...)...)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	res := CmdResult{
		Stdout: outBuf.String(),
		Stderr: errBuf.String(),
	}
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			res.ExitCode = exitErr.ExitCode()
		} else {
			res.ExitCode = 1
		}
		return res, err
	}
	return res, nil
}

// InstallService writes the systemd user unit and optionally enables + starts it.
func InstallService(enable bool, execStart string) (string, error) {
	unitPath := GetUnitPath()
	if err := os.MkdirAll(filepath.Dir(unitPath), 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(unitPath, []byte(RenderUnitFile(execStart)), 0o644); err != nil {
		return "", err
	}
	if res, err := runSystemctl("daemon-reload"); err != nil {
		return "", fmt.Errorf("systemctl daemon-reload failed: %s (%w)", strings.TrimSpace(res.Stderr), err)
	}
	if enable {
		if res, err := runSystemctl("enable", ServiceName); err != nil {
			return "", fmt.Errorf("systemctl enable failed: %s (%w)", strings.TrimSpace(res.Stderr), err)
		}
		if res, err := runSystemctl("restart", ServiceName); err != nil {
			return "", fmt.Errorf("systemctl restart failed: %s (%w)", strings.TrimSpace(res.Stderr), err)
		}
	}
	return unitPath, nil
}

// UninstallService disables, stops, and removes the systemd user unit.
func UninstallService() (bool, error) {
	unitPath := GetUnitPath()
	_, _ = runSystemctl("disable", "--now", ServiceName)
	existed := false
	if _, err := os.Stat(unitPath); err == nil {
		existed = true
		if err := os.Remove(unitPath); err != nil {
			return false, err
		}
	}
	_, _ = runSystemctl("daemon-reload")
	return existed, nil
}

// ServiceAction runs start, stop, restart, or status on the user service.
func ServiceAction(action string) CmdResult {
	res, _ := runSystemctl(action, ServiceName)
	return res
}

// GetServiceState returns a concise status string (active, inactive, failed, not-installed, unavailable).
func GetServiceState() string {
	if _, err := os.Stat(GetUnitPath()); errors.Is(err, os.ErrNotExist) {
		return "not-installed"
	}
	if _, err := exec.LookPath("systemctl"); err != nil {
		return "unavailable"
	}
	res, _ := runSystemctl("is-active", ServiceName)
	st := strings.TrimSpace(res.Stdout)
	if st == "" {
		return "unknown"
	}
	return st
}

// SignalServiceSync sends SIGUSR1 to the running user service to trigger an immediate sync.
func SignalServiceSync() bool {
	if GetServiceState() != "active" {
		return false
	}
	res, err := runSystemctl("kill", "-s", "SIGUSR1", ServiceName)
	return err == nil && res.ExitCode == 0
}

// LogEntry represents a single structured log line from systemd's journal.
type LogEntry struct {
	Timestamp float64 `json:"timestamp"`
	Priority  int     `json:"priority"`
	Level     string  `json:"level"` // debug | info | warn | error
	Message   string  `json:"message"`
}

func journalMessageString(raw any) string {
	switch v := raw.(type) {
	case string:
		return v
	case []any:
		buf := make([]byte, 0, len(v))
		for _, item := range v {
			if n, ok := item.(float64); ok && n >= 0 && n <= 255 {
				buf = append(buf, byte(n))
			}
		}
		return string(buf)
	default:
		return ""
	}
}

func classifyLogLevel(priority int, msg string) string {
	if strings.Contains(msg, "level=ERROR") {
		return "error"
	}
	if strings.Contains(msg, "level=WARN") {
		return "warn"
	}
	if strings.Contains(msg, "level=DEBUG") {
		return "debug"
	}
	if strings.Contains(msg, "level=INFO") {
		return "info"
	}
	switch {
	case priority <= 3:
		return "error"
	case priority == 4:
		return "warn"
	case priority >= 7:
		return "debug"
	default:
		return "info"
	}
}

// ParseJournalJSONLines parses newline-delimited `journalctl -o json` output into LogEntry slices.
func ParseJournalJSONLines(raw []byte) []LogEntry {
	entries := make([]LogEntry, 0)
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(line), &obj); err != nil {
			continue
		}
		msg := strings.TrimSpace(journalMessageString(obj["MESSAGE"]))
		if msg == "" {
			continue
		}
		var ts float64
		if rawTS, ok := obj["__REALTIME_TIMESTAMP"].(string); ok {
			if usec, err := strconv.ParseInt(rawTS, 10, 64); err == nil {
				ts = float64(usec) / 1e6
			}
		}
		priority := 6
		if rawPrio, ok := obj["PRIORITY"].(string); ok {
			if p, err := strconv.Atoi(rawPrio); err == nil {
				priority = p
			}
		}
		entries = append(entries, LogEntry{
			Timestamp: ts,
			Priority:  priority,
			Level:     classifyLogLevel(priority, msg),
			Message:   msg,
		})
	}
	return entries
}

// ReadServiceLogs returns up to lines recent journald log entries for icloud-sync.service.
func ReadServiceLogs(lines int) ([]LogEntry, error) {
	if lines <= 0 {
		lines = 50
	}
	if lines > 500 {
		lines = 500
	}
	if _, err := exec.LookPath("journalctl"); err != nil {
		return nil, fmt.Errorf("journalctl not found: %w", err)
	}
	cmd := exec.Command("journalctl", "--user", "-u", ServiceName, "-n", strconv.Itoa(lines), "--no-pager", "-o", "json")
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errBuf.String())
		if msg != "" {
			return nil, fmt.Errorf("journalctl failed: %s", msg)
		}
		return nil, err
	}
	return ParseJournalJSONLines(outBuf.Bytes()), nil
}

// TailServiceLogs streams journalctl logs for the user service to stdout/stderr.
func TailServiceLogs(lines int, follow bool) int {
	args := []string{"--user", "-u", ServiceName, "-n", strconv.Itoa(lines), "--no-pager"}
	if follow {
		args = append(args, "-f")
	}
	cmd := exec.Command("journalctl", args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Stdin = os.Stdin
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.ExitCode()
		}
		return 1
	}
	return 0
}
