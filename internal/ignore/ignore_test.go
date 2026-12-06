package ignore_test

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/jpo/omarchy-icloud-sync/internal/config"
	"github.com/jpo/omarchy-icloud-sync/internal/ignore"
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
	f, err := ignore.FromLocalDir(dir, []string{"*.tmp"}, nil)
	if err != nil {
		t.Fatalf("FromLocalDir failed: %v", err)
	}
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

func TestFromLocalDirErrorsOnUnreadableIcloudIgnore(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root bypasses chmod 0000")
	}
	dir := t.TempDir()
	igPath := filepath.Join(dir, ".icloudignore")
	if err := os.WriteFile(igPath, []byte("secret.txt\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(igPath, 0o000); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(igPath, 0o644) }()

	if _, err := ignore.FromLocalDir(dir, nil, nil); err == nil {
		t.Fatal("expected error when .icloudignore exists but is unreadable")
	}
}

func TestFromLocalDirErrorsOnDanglingSymlink(t *testing.T) {
	tmp := t.TempDir()
	dir := filepath.Join(tmp, "sync")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(tmp, "rules.txt")
	if err := os.WriteFile(target, []byte("private.txt\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	igPath := filepath.Join(dir, ".icloudignore")
	if err := os.Symlink(target, igPath); err != nil {
		t.Fatal(err)
	}

	// Valid symlink should load rules normally.
	f, err := ignore.FromLocalDir(dir, nil, nil)
	if err != nil {
		t.Fatalf("FromLocalDir failed on valid symlink: %v", err)
	}
	if !f.IsIgnored("private.txt") {
		t.Fatal("expected private.txt to be ignored via valid .icloudignore symlink")
	}

	// Rename target so .icloudignore becomes a dangling symlink -> must fail closed!
	if err := os.Rename(target, filepath.Join(tmp, "rules-renamed.txt")); err != nil {
		t.Fatal(err)
	}
	if _, err := ignore.FromLocalDir(dir, nil, nil); err == nil {
		t.Fatal("expected error when .icloudignore is a dangling symlink")
	}
}

func TestPathFilterUTF8AndInvalidBracketDoesNotPanic(t *testing.T) {
	f := ignore.New([]string{"café", "résumé-*.pdf", "[z-a]"}, nil)
	if !f.IsIgnored("café") {
		t.Error("expected literal UTF-8 rule 'café' to match 'café'")
	}
	if !f.IsIgnored("docs/café") {
		t.Error("expected basename UTF-8 rule 'café' to match 'docs/café'")
	}
	if !f.IsIgnored("résumé-2026.pdf") {
		t.Error("expected UTF-8 glob 'résumé-*.pdf' to match")
	}
	// Malformed bracket range must not panic and should fall back to literal match.
	if f.IsIgnored("m") {
		t.Error("malformed range [z-a] should not match 'm'")
	}
	if !f.IsIgnored("[z-a]") {
		t.Error("malformed range [z-a] should fall back to literal match")
	}
}

func TestRecursiveGlobPrefixPatternsMatchWildcards(t *testing.T) {
	f := ignore.New([]string{"private-*/**", "docs/secret-*/**", "build-?/**"}, nil)

	mustIgnore := []string{
		"private-team",
		"private-team/notes.txt",
		"nested/private-team/deep/file.txt",
		"docs/secret-alpha",
		"docs/secret-alpha/plan.md",
		"docs/secret-alpha/sub/key.txt",
		"build-1/out.bin",
		"sub/build-a/out.bin",
	}
	for _, p := range mustIgnore {
		if !f.IsIgnored(p) {
			t.Errorf("expected %q to be ignored", p)
		}
	}

	mustAllow := []string{
		"public/notes.txt",
		"other/secret-alpha/plan.md",
		"build-12/out.bin",
	}
	for _, p := range mustAllow {
		if f.IsIgnored(p) {
			t.Errorf("expected %q NOT to be ignored", p)
		}
	}
}

func TestIgnoreRulesRejectFIFO(t *testing.T) {
	dir := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(dir, ".icloudignore"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := ignore.FromLocalDir(dir, nil, nil); err == nil {
		t.Fatal("expected a regular-file error")
	}
}
