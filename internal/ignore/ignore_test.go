package ignore_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/jpo/icloud-sync/internal/config"
	"github.com/jpo/icloud-sync/internal/ignore"
)

func TestPathFilterPatternsAndIncludeFolders(t *testing.T) {
	f := ignore.New(config.DefaultIgnorePatterns, []string{"Documents/Work", "Notes"})

	// Ancestor directory of included folder should be traversable
	if !f.ShouldSync("Documents", true) {
		t.Error("expected ancestor dir Documents to be included")
	}
	if f.ShouldSync("Documents", false) {
		t.Error("expected file named Documents not to be included")
	}
	if !f.ShouldSync("Documents/Work/report.pdf", false) {
		t.Error("expected included file to sync")
	}
	if f.ShouldSync("Photos/pic.jpg", false) {
		t.Error("expected excluded folder to be skipped")
	}
	if f.ShouldSync("Documents/Work/.DS_Store", false) {
		t.Error("expected .DS_Store to be ignored")
	}
	if f.ShouldSync("Documents/Work/.git/config", false) {
		t.Error("expected .git/** to be ignored")
	}
	if f.ShouldSync("Notes/.icloud-sync-tmp-abc123", false) {
		t.Error("expected temp download file to be ignored")
	}
}

func TestPathFilterLoadsIcloudIgnore(t *testing.T) {
	dir := t.TempDir()
	err := os.WriteFile(filepath.Join(dir, ".icloudignore"), []byte("# comment\n*.log\nsecret/**\n"), 0o644)
	if err != nil {
		t.Fatal(err)
	}
	f := ignore.FromLocalDir(dir, []string{"*.tmp"}, nil)
	if !f.IsIgnored("app.log") {
		t.Error("expected *.log to be ignored")
	}
	if !f.IsIgnored("secret/keys.txt") {
		t.Error("expected secret/** to be ignored")
	}
	if !f.IsIgnored("foo.tmp") {
		t.Error("expected *.tmp to be ignored")
	}
	if f.IsIgnored("readme.md") {
		t.Error("expected readme.md not to be ignored")
	}
}
