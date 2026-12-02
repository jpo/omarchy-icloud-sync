package ignore

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
)

// PathFilter filters relative POSIX paths against ignore globs and include_folders.
type PathFilter struct {
	IgnorePatterns []string
	IncludeFolders []string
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
	return &PathFilter{
		IgnorePatterns: ig,
		IncludeFolders: inc,
	}
}

// FromLocalDir builds a PathFilter combining config patterns and an optional .icloudignore file.
func FromLocalDir(localDir string, ignorePatterns, includeFolders []string) *PathFilter {
	patterns := make([]string, 0, len(ignorePatterns)+8)
	patterns = append(patterns, ignorePatterns...)

	ignoreFile := filepath.Join(localDir, ".icloudignore")
	if data, err := os.ReadFile(ignoreFile); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			line = strings.TrimSpace(line)
			if line != "" && !strings.HasPrefix(line, "#") {
				patterns = append(patterns, line)
			}
		}
	}
	return New(patterns, includeFolders)
}

// IsIgnored returns true if relPath (POSIX, no leading slash) should be ignored.
func (f *PathFilter) IsIgnored(relPath string) bool {
	norm := strings.Trim(relPath, "/")
	if norm == "" {
		return false
	}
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

func matchPattern(norm string, parts []string, pattern string) bool {
	pat := strings.Trim(pattern, "/")
	if pat == "" {
		return false
	}

	// Directory-prefix glob like ".git/**" or "node_modules/**"
	if strings.HasSuffix(pat, "/**") {
		prefix := pat[:len(pat)-3]
		if norm == prefix || strings.HasPrefix(norm, prefix+"/") {
			return true
		}
		if !strings.Contains(prefix, "/") {
			for _, part := range parts {
				if part == prefix {
					return true
				}
			}
		}
		return false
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
	i, n := 0, len(pat)
	for i < n {
		c := pat[i]
		i++
		switch c {
		case '*':
			b.WriteString(".*")
		case '?':
			b.WriteByte('.')
		case '[':
			j := i
			if j < n && pat[j] == '!' {
				j++
			}
			if j < n && pat[j] == ']' {
				j++
			}
			for j < n && pat[j] != ']' {
				j++
			}
			if j >= n {
				b.WriteString(`\[`)
			} else {
				stuff := pat[i:j]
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
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	b.WriteByte('$')
	return regexp.MustCompile(b.String())
}
