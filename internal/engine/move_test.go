package engine

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestConflictMoveLeavesOccupiedDestinationIntact(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "local"), filepath.Join(dir, "conflict")
	for _, p := range []string{src, dst} {
		if err := os.WriteFile(p, []byte(filepath.Base(p)), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := movePath(src, dst); !errors.Is(err, os.ErrExist) {
		t.Fatalf("expected a collision, got %v", err)
	}
	for _, p := range []string{src, dst} {
		if data, err := os.ReadFile(p); err != nil || string(data) != filepath.Base(p) {
			t.Fatalf("file changed: %q, %v", data, err)
		}
	}
}
