package systemd

import (
	"os"
	"path/filepath"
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
	for _, directive := range []string{"After=graphical-session.target", "UMask=0077", "NoNewPrivileges=yes", "RestrictSUIDSGID=yes"} {
		if !strings.Contains(unit, directive) {
			t.Errorf("unit missing directive %q:\n%s", directive, unit)
		}
	}
	if strings.Contains(unit, "network-online.target") {
		t.Errorf("user unit should not reference system-only network-online.target:\n%s", unit)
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

func TestResolveExecStartFromUnit(t *testing.T) {
	newBin := "/home/user/.local/bin/icloud-sync"

	cases := []struct {
		name   string
		unit   string
		want   string
		wantOK bool
	}{
		{
			name: "preserves custom config path",
			unit: "[Unit]\nDescription=test\n\n[Service]\nExecStart=/usr/bin/icloud-sync daemon --config /custom/config.toml\n",
			want: newBin + " daemon --config /custom/config.toml",
			wantOK: true,
		},
		{
			name: "preserves quoted binary and escaped custom config path",
			unit: "[Service]\nExecStart=\"/opt/my app/100%%/icloud-sync\" daemon --config \"/tmp/my configs/100%%.toml\"\n",
			want: newBin + ` daemon --config "/tmp/my configs/100%%.toml"`,
			wantOK: true,
		},
		{
			name: "preserves equals syntax and extra flags",
			unit: "[Service]\nExecStart=/usr/bin/icloud-sync daemon -v --config='/custom/my config.toml'\n",
			want: newBin + " daemon -v --config='/custom/my config.toml'",
			wantOK: true,
		},
		{
			name: "respects comments, sections, and ExecStart reset",
			unit: strings.Join([]string{
				"[Unit]",
				"ExecStart=/wrong/section daemon --config /nope.toml",
				"[Service]",
				"# ExecStart=/old/bin daemon --config /commented.toml",
				"ExecStart=/old/bin daemon --config /first.toml",
				"ExecStart=",
				"ExecStart=/usr/bin/icloud-sync daemon --config /active.toml",
				"[Install]",
				"WantedBy=default.target",
			}, "\n"),
			want: newBin + " daemon --config /active.toml",
			wantOK: true,
		},
		{
			name: "handles line continuations",
			unit: "[Service]\nExecStart=/usr/bin/icloud-sync \\\n  daemon --config /multiline/config.toml\n",
			want: newBin + " daemon --config /multiline/config.toml",
			wantOK: true,
		},
		{
			name: "rejects non-daemon command",
			unit: "[Service]\nExecStart=/usr/bin/icloud-sync sync --config /custom.toml\n",
			wantOK: false,
		},
		{
			name: "rejects unterminated quote",
			unit: "[Service]\nExecStart=\"/usr/bin/icloud-sync daemon --config /custom.toml\n",
			wantOK: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := resolveExecStartFromUnit(tc.unit, newBin)
			if ok != tc.wantOK {
				t.Fatalf("resolveExecStartFromUnit ok=%v, want %v (got=%q)", ok, tc.wantOK, got)
			}
			if ok && got != tc.want {
				t.Fatalf("resolveExecStartFromUnit = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestResolveExecStartPreservingExisting(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", tmp)

	// Without an existing unit, falls back to ResolveExecStart().
	if got, want := ResolveExecStartPreservingExisting(), ResolveExecStart(); got != want {
		t.Fatalf("without existing unit: got %q, want %q", got, want)
	}

	unitPath := GetUnitPath()
	if err := os.MkdirAll(filepath.Dir(unitPath), 0o755); err != nil {
		t.Fatal(err)
	}
	existing := RenderUnitFile(`/old/bin/icloud-sync daemon --config "/tmp/my configs/100%%.toml"`)
	if err := os.WriteFile(unitPath, []byte(existing), 0o644); err != nil {
		t.Fatal(err)
	}

	got := ResolveExecStartPreservingExisting()
	wantSuffix := ` daemon --config "/tmp/my configs/100%%.toml"`
	if !strings.HasSuffix(got, wantSuffix) {
		t.Fatalf("expected preserved custom config suffix %q, got %q", wantSuffix, got)
	}
	if strings.HasPrefix(got, "/old/bin/icloud-sync") {
		t.Fatalf("expected old binary path to be replaced, got %q", got)
	}
}
