package notify

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSanitizeNotificationText(t *testing.T) {
	got := sanitizeNotificationText("<b>Alert</b> & \x1b[31mred\nline", 200)
	want := "&lt;b&gt;Alert&lt;/b&gt; &amp;  [31mred line"
	if got != want {
		t.Fatalf("sanitizeNotificationText = %q, want %q", got, want)
	}
}

func TestSendUsesEndOfOptionsSeparator(t *testing.T) {
	binDir := t.TempDir()
	outFile := filepath.Join(binDir, "args.txt")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + outFile + "\n"
	fakeBin := filepath.Join(binDir, "notify-send")
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir)

	n := New("icloud-sync", time.Minute)
	if !n.Send("-i", "--urgency=critical <script>", UrgencyNormal, "k") {
		t.Fatal("expected Send to succeed with fake notify-send")
	}
	raw, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	// Expected: --app-name, icloud-sync, --urgency, normal, --, -i, --urgency=critical &lt;script&gt;
	if len(lines) != 7 || lines[4] != "--" || lines[5] != "-i" || lines[6] != "--urgency=critical &lt;script&gt;" {
		t.Fatalf("unexpected notify-send argv: %q", lines)
	}
}
