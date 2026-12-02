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
