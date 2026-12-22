package ignore

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
)

// PathFilter filters relative POSIX paths against ignore globs, literal excluded prefixes, and include_folders.
type PathFilter struct {
	IgnorePatterns   []string
	IncludeFolders   []string
	ExcludedPrefixes []string

	compiled       bool
	matchAll       bool
	exactSegments  map[string]struct{}
	prefixSegments []string
	suffixSegments []string
	segmentRegexps []*regexp.Regexp
	pathMatchers   []compiledPathMatcher
}

type compiledPathMatcher struct {
	exact     string
	dirPrefix string
	re        *regexp.Regexp
	reChild   *regexp.Regexp
}

// AddExcludedPrefix adds a literal relative POSIX path prefix (e.g. an app-internal state dir
// located inside local_dir) that is always excluded from both local and remote planning.
func (f *PathFilter) AddExcludedPrefix(relPrefix string) {
	pfx := strings.Trim(strings.TrimSpace(relPrefix), "/")
	if pfx == "" || pfx == "." {
		return
	}
	for _, existing := range f.ExcludedPrefixes {
		if existing == pfx {
			return
		}
	}
	f.ExcludedPrefixes = append(f.ExcludedPrefixes, pfx)
}

// New creates a PathFilter from ignore patterns and include folders.
func New(ignorePatterns, includeFolders []string) *PathFilter {
	ig := make([]string, 0, len(ignorePatterns))
	for _, p := range ignorePatterns {
		p = strings.TrimSpace(p)
		if p != "" && !strings.HasPrefix(p, "#") {
			ig = append(ig, p)
		}
	}
	inc := make([]string, 0, len(includeFolders))
	for _, f := range includeFolders {
		f = strings.Trim(strings.TrimSpace(f), "/")
		if f != "" {
			inc = append(inc, f)
		}
	}
	pf := &PathFilter{
		IgnorePatterns: ig,
		IncludeFolders: inc,
	}
	pf.compile()
	return pf
}

func hasGlobMeta(pat string) bool {
	return strings.ContainsAny(pat, "*?[")
}

func (f *PathFilter) compileSegmentPattern(pat string) {
	if pat == "" {
		return
	}
	if pat == "*" {
		f.matchAll = true
		return
	}
	if !hasGlobMeta(pat) {
		if f.exactSegments == nil {
			f.exactSegments = make(map[string]struct{})
		}
		f.exactSegments[pat] = struct{}{}
		return
	}
	if strings.Count(pat, "*") == 1 && !strings.ContainsAny(pat, "?[") {
		if strings.HasPrefix(pat, "*") {
			f.suffixSegments = append(f.suffixSegments, pat[1:])
			return
		}
		if strings.HasSuffix(pat, "*") {
			f.prefixSegments = append(f.prefixSegments, pat[:len(pat)-1])
			return
		}
	}
	f.segmentRegexps = append(f.segmentRegexps, compileFnmatch(pat))
}

func (f *PathFilter) compile() {
	f.compiled = true
	f.matchAll = false
	f.exactSegments = nil
	f.prefixSegments = nil
	f.suffixSegments = nil
	f.segmentRegexps = nil
	f.pathMatchers = nil

	for _, pattern := range f.IgnorePatterns {
		pat := strings.Trim(pattern, "/")
		if pat == "" {
			continue
		}
		if strings.HasSuffix(pat, "/**") {
			prefix := pat[:len(pat)-3]
			if prefix == "" {
				f.matchAll = true
				return
			}
			if !strings.Contains(prefix, "/") {
				f.compileSegmentPattern(prefix)
				continue
			}
			if !hasGlobMeta(prefix) {
				f.pathMatchers = append(f.pathMatchers, compiledPathMatcher{
					exact:     prefix,
					dirPrefix: prefix + "/",
				})
				continue
			}
			f.pathMatchers = append(f.pathMatchers, compiledPathMatcher{
				re:      compileFnmatch(prefix),
				reChild: compileFnmatch(prefix + "/*"),
			})
			continue
		}
		if strings.Contains(pat, "/") {
			if !hasGlobMeta(pat) {
				f.pathMatchers = append(f.pathMatchers, compiledPathMatcher{exact: pat})
			} else {
				f.pathMatchers = append(f.pathMatchers, compiledPathMatcher{re: compileFnmatch(pat)})
			}
			continue
		}
		f.compileSegmentPattern(pat)
	}
}

// FromLocalDir builds a PathFilter combining config patterns and an optional .icloudignore file.
// A missing .icloudignore is treated as optional; any other stat/read error (including a dangling
// symlink, EACCES, or EIO) is returned so sync never silently uploads files that .icloudignore
// intended to exclude.
func FromLocalDir(localDir string, ignorePatterns, includeFolders []string) (*PathFilter, error) {
	patterns := make([]string, 0, len(ignorePatterns)+8)
	patterns = append(patterns, ignorePatterns...)

	ignoreFile := filepath.Join(localDir, ".icloudignore")
	if _, err := os.Lstat(ignoreFile); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("failed to stat %s: %w", ignoreFile, err)
		}
	} else {
		f, err := os.OpenFile(ignoreFile, os.O_RDONLY|syscall.O_NONBLOCK, 0)
		if err != nil {
			return nil, fmt.Errorf("failed to open %s: %w", ignoreFile, err)
		}
		defer f.Close()
		st, err := f.Stat()
		if err != nil {
			return nil, err
		}
		if !st.Mode().IsRegular() {
			return nil, fmt.Errorf("%s must be a regular file", ignoreFile)
		}
		data, err := io.ReadAll(f)
		if err != nil {
			return nil, fmt.Errorf("failed to read %s: %w", ignoreFile, err)
		}
		for _, line := range strings.Split(string(data), "\n") {
			line = strings.TrimSpace(line)
			if line != "" && !strings.HasPrefix(line, "#") {
				patterns = append(patterns, line)
			}
		}
	}
	return New(patterns, includeFolders), nil
}

// IsIgnored returns true if relPath (POSIX, no leading slash) should be ignored.
func (f *PathFilter) IsIgnored(relPath string) bool {
	norm := strings.Trim(relPath, "/")
	if norm == "" {
		return false
	}
	for _, pfx := range f.ExcludedPrefixes {
		if norm == pfx || (len(norm) > len(pfx) && norm[len(pfx)] == '/' && strings.HasPrefix(norm, pfx)) {
			return true
		}
	}
	if !f.compiled && len(f.IgnorePatterns) > 0 {
		parts := strings.Split(norm, "/")
		for _, part := range parts {
			if strings.HasPrefix(part, ".icloud-sync-tmp-") {
				return true
			}
		}
		for _, pattern := range f.IgnorePatterns {
			if matchPattern(norm, parts, pattern) {
				return true
			}
		}
		return false
	}
	if f.matchAll {
		return true
	}

	for rem := norm; ; {
		var part string
		idx := strings.IndexByte(rem, '/')
		if idx < 0 {
			part = rem
		} else {
			part = rem[:idx]
		}
		if strings.HasPrefix(part, ".icloud-sync-tmp-") {
			return true
		}
		if f.exactSegments != nil {
			if _, ok := f.exactSegments[part]; ok {
				return true
			}
		}
		for _, pfx := range f.prefixSegments {
			if strings.HasPrefix(part, pfx) {
				return true
			}
		}
		for _, sfx := range f.suffixSegments {
			if strings.HasSuffix(part, sfx) {
				return true
			}
		}
		for _, re := range f.segmentRegexps {
			if re.MatchString(part) {
				return true
			}
		}
		if idx < 0 {
			break
		}
		rem = rem[idx+1:]
	}

	for i := range f.pathMatchers {
		m := &f.pathMatchers[i]
		if m.exact != "" && norm == m.exact {
			return true
		}
		if m.dirPrefix != "" && strings.HasPrefix(norm, m.dirPrefix) {
			return true
		}
		if m.re != nil && m.re.MatchString(norm) {
			return true
		}
		if m.reChild != nil && m.reChild.MatchString(norm) {
			return true
		}
	}
	return false
}

// IsIncluded returns true if relPath falls inside configured IncludeFolders (or all if empty).
// For directories, ancestor folders of an included folder are also included so traversal can descend.
func (f *PathFilter) IsIncluded(relPath string, isDir bool) bool {
	if len(f.IncludeFolders) == 0 {
		return true
	}
	norm := strings.Trim(relPath, "/")
	if norm == "" {
		return true
	}
	for _, folder := range f.IncludeFolders {
		if norm == folder || strings.HasPrefix(norm, folder+"/") {
			return true
		}
		if isDir && strings.HasPrefix(folder, norm+"/") {
			return true
		}
	}
	return false
}

// ShouldSync returns true if relPath is included and not ignored.
func (f *PathFilter) ShouldSync(relPath string, isDir bool) bool {
	return f.IsIncluded(relPath, isDir) && !f.IsIgnored(relPath)
}

// Signature returns a deterministic hash of all active ignore patterns and include folders.
// Used to invalidate cached folder fingerprints whenever filtering rules change.
func (f *PathFilter) Signature() string {
	h := sha256.New()
	h.Write([]byte("ignore:\n"))
	for _, p := range f.IgnorePatterns {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	h.Write([]byte("\ninclude:\n"))
	for _, inc := range f.IncludeFolders {
		h.Write([]byte(inc))
		h.Write([]byte{0})
	}
	if len(f.ExcludedPrefixes) > 0 {
		h.Write([]byte("\nexcluded:\n"))
		for _, pfx := range f.ExcludedPrefixes {
			h.Write([]byte(pfx))
			h.Write([]byte{0})
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

func matchPattern(norm string, parts []string, pattern string) bool {
	pat := strings.Trim(pattern, "/")
	if pat == "" {
		return false
	}

	// Directory-prefix glob like ".git/**", "node_modules/**", "private-*/**", or "docs/private-*/**"
	if strings.HasSuffix(pat, "/**") {
		prefix := pat[:len(pat)-3]
		if prefix == "" {
			return true
		}
		if !strings.Contains(prefix, "/") {
			for _, part := range parts {
				if fnmatchCase(part, prefix) {
					return true
				}
			}
			return false
		}
		return fnmatchCase(norm, prefix) || fnmatchCase(norm, prefix+"/*")
	}

	// Pattern with a path separator matches full relative path (fnmatchcase semantics, * crosses /).
	if strings.Contains(pat, "/") {
		return fnmatchCase(norm, pat)
	}

	// Basename pattern matches any path segment.
	for _, part := range parts {
		if fnmatchCase(part, pat) {
			return true
		}
	}
	return false
}

var (
	fnmatchCacheMu sync.RWMutex
	fnmatchCache   = map[string]*regexp.Regexp{}
)

// fnmatchCase implements Python's fnmatch.fnmatchcase semantics (* matches anything including '/').
func fnmatchCase(s, pat string) bool {
	fnmatchCacheMu.RLock()
	re, ok := fnmatchCache[pat]
	fnmatchCacheMu.RUnlock()
	if !ok {
		re = compileFnmatch(pat)
		fnmatchCacheMu.Lock()
		fnmatchCache[pat] = re
		fnmatchCacheMu.Unlock()
	}
	return re.MatchString(s)
}

func compileFnmatch(pat string) *regexp.Regexp {
	var b strings.Builder
	b.WriteString("(?s)^")
	runes := []rune(pat)
	i, n := 0, len(runes)
	for i < n {
		r := runes[i]
		i++
		switch r {
		case '*':
			b.WriteString(".*")
		case '?':
			b.WriteByte('.')
		case '[':
			j := i
			if j < n && runes[j] == '!' {
				j++
			}
			if j < n && runes[j] == ']' {
				j++
			}
			for j < n && runes[j] != ']' {
				j++
			}
			if j >= n {
				b.WriteString(`\[`)
			} else {
				stuff := string(runes[i:j])
				stuff = strings.ReplaceAll(stuff, `\`, `\\`)
				if strings.HasPrefix(stuff, "!") {
					stuff = "^" + stuff[1:]
				} else if strings.HasPrefix(stuff, "^") {
					stuff = `\` + stuff
				}
				b.WriteByte('[')
				b.WriteString(stuff)
				b.WriteByte(']')
				i = j + 1
			}
		default:
			b.WriteString(regexp.QuoteMeta(string(r)))
		}
	}
	b.WriteByte('$')
	re, err := regexp.Compile(b.String())
	if err != nil {
		// Malformed bracket expression (e.g., [z-a]): fall back to exact literal matching instead of panicking.
		return regexp.MustCompile("(?s)^" + regexp.QuoteMeta(pat) + "$")
	}
	return re
}
