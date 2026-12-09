package systemd

import (
	"strings"
	"testing"
)

func TestFormatSystemdBinaryAndRenderUnitHardening(t *testing.T) {
	if got := formatSystemdBinary(`/home/user name/100%/icloud-sync`); got != `"/home/user name/100%%/icloud-sync"` {
		t.Fatalf("formatSystemdBinary = %q", got)
	}
	unit := RenderUnitFile("/usr/local/bin/icloud-sync daemon\nExecStartPost=/bin/evil")
	if strings.Contains(unit, "\nExecStartPost=") {
		t.Fatalf("newline injection allowed in RenderUnitFile:\n%s", unit)
	}
	for _, directive := range []string{"UMask=0077", "NoNewPrivileges=yes", "RestrictSUIDSGID=yes"} {
		if !strings.Contains(unit, directive) {
			t.Errorf("unit missing hardening directive %q:\n%s", directive, unit)
		}
	}
}

func TestParseJournalJSONLines(t *testing.T) {
	raw := strings.Join([]string{
		`{"__REALTIME_TIMESTAMP":"1700000001500000","PRIORITY":"6","MESSAGE":"time=2026-12-06T12:00:00Z level=INFO msg=\"sync finished\" uploaded=2"}`,
		`{"__REALTIME_TIMESTAMP":"1700000002000000","PRIORITY":"6","MESSAGE":"time=2026-12-06T12:00:01Z level=WARN msg=\"rate limited\""}`,
		`{"__REALTIME_TIMESTAMP":"1700000003000000","PRIORITY":"6","MESSAGE":[101,114,114,111,114,32,108,105,110,101]}`,
		`{"__REALTIME_TIMESTAMP":"1700000004000000","PRIORITY":"3","MESSAGE":"fatal daemon error"}`,
		`not-valid-json`,
	}, "\n")

	entries := ParseJournalJSONLines([]byte(raw))
	if len(entries) != 4 {
		t.Fatalf("expected 4 entries, got %d: %+v", len(entries), entries)
	}
	if entries[0].Level != "info" || entries[0].Timestamp != 1700000001.5 {
		t.Fatalf("unexpected entry[0]: %+v", entries[0])
	}
	if entries[1].Level != "warn" {
		t.Fatalf("expected slog level=WARN to classify as warn, got %+v", entries[1])
	}
	if entries[2].Message != "error line" {
		t.Fatalf("expected byte-array MESSAGE decode to 'error line', got %q", entries[2].Message)
	}
	if entries[3].Level != "error" || entries[3].Priority != 3 {
		t.Fatalf("expected priority 3 to classify as error, got %+v", entries[3])
	}
}

func TestResolveExecStartWithConfig(t *testing.T) {
	cmd := ResolveExecStartWithConfig("/tmp/my configs/100%.toml")
	if !strings.Contains(cmd, " daemon --config ") {
		t.Fatalf("expected daemon --config in %q", cmd)
	}
	if !strings.HasSuffix(cmd, `"/tmp/my configs/100%%.toml"`) {
		t.Fatalf("expected properly quoted and escaped config path in %q", cmd)
	}
}
