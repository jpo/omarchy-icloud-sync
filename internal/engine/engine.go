package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"

	"github.com/jpo/omarchy-icloud-sync/internal/config"
	"github.com/jpo/omarchy-icloud-sync/internal/ignore"
	"github.com/jpo/omarchy-icloud-sync/internal/models"
	"github.com/jpo/omarchy-icloud-sync/internal/planner"
	"github.com/jpo/omarchy-icloud-sync/internal/state"
)

const ExpandSubtreeThreshold = 500

type ScanProgressCallback func(foldersScanned, itemsFound int, currentPath string)
type StatusCallback func(msg string)

// SyncProgress provides optional callbacks invoked during a sync run.
type SyncProgress struct {
	OnPhase        func(phase string)
	OnScanRemote   ScanProgressCallback
	OnStatus       StatusCallback
	OnPlanReady    func(localCount, remoteCount int, actions []models.SyncAction)
	OnActionStart  func(idx, total int, action models.SyncAction)
	OnActionDone   func(idx, total int, action models.SyncAction, err error)
	OnSubtreeStart func(idx, total int, unitRel string, estFiles *int)
	OnSubtreeDone  func(idx, total int, unitRel string, unitResult *models.SyncResult)
}

// ListTreeOptions configures remote tree/subtree scanning.
type ListTreeOptions struct {
	OnProgress     ScanProgressCallback
	OnStatus       StatusCallback
	FolderCache    map[string]state.FolderFingerprint
	CachedBaseline map[string]state.SyncRecord
}

// RemoteDriveBackend is the core interface implemented by the iCloud Drive adapter and test fakes.
type RemoteDriveBackend interface {
	ListTree(ctx context.Context, pathFilter *ignore.PathFilter, opts ListTreeOptions) (map[string]models.RemoteItem, error)
	DownloadFile(ctx context.Context, remote models.RemoteItem, destPath string) error
	UploadFile(ctx context.Context, relPath string, localPath string, existing *models.RemoteItem) (models.RemoteItem, error)
	Mkdir(ctx context.Context, relPath string) (models.RemoteItem, error)
	Delete(ctx context.Context, remote models.RemoteItem, useTrash bool) error
}

// StreamingDriveBackend is an optional extension enabling smallest-first checkpointed per-subtree sync.
type StreamingDriveBackend interface {
	RemoteDriveBackend
	ListRootEntries(ctx context.Context, pathFilter *ignore.PathFilter) (map[string]models.RemoteItem, error)
	ListDirectChildren(ctx context.Context, relPath string, pathFilter *ignore.PathFilter) (map[string]models.RemoteItem, error)
	ListSubtree(ctx context.Context, rootRelPath string, pathFilter *ignore.PathFilter, opts ListTreeOptions) (map[string]models.RemoteItem, error)
}

// FolderFingerprintMatches returns true only when all server-side subtree stats match.
func FolderFingerprintMatches(remote models.RemoteItem, cached state.FolderFingerprint) bool {
	return remote.DrivewsID == cached.DrivewsID &&
		remote.ETag != nil && cached.ETag != nil && *remote.ETag == *cached.ETag &&
		remote.DirectChildrenCount != nil && cached.DirectChildrenCount != nil && *remote.DirectChildrenCount == *cached.DirectChildrenCount &&
		remote.FileCount != nil && cached.FileCount != nil && *remote.FileCount == *cached.FileCount &&
		remote.AssetQuota != nil && cached.AssetQuota != nil && *remote.AssetQuota == *cached.AssetQuota
}

type maxDownloadBytesKey struct{}

// WithMaxDownloadBytes attaches a hard download byte limit to ctx for DownloadFile backends.
func WithMaxDownloadBytes(ctx context.Context, limit *int64) context.Context {
	if limit == nil || *limit <= 0 {
		return ctx
	}
	return context.WithValue(ctx, maxDownloadBytesKey{}, *limit)
}

// MaxDownloadBytesFromContext returns the hard download byte limit from ctx, if configured.
func MaxDownloadBytesFromContext(ctx context.Context) (int64, bool) {
	if ctx == nil {
		return 0, false
	}
	v, ok := ctx.Value(maxDownloadBytesKey{}).(int64)
	if !ok || v <= 0 {
		return 0, false
	}
	return v, true
}

// openRegularNoFollow opens a regular file without following a final symlink.
func openRegularNoFollow(filePath string) (*os.File, os.FileInfo, error) {
	f, err := os.OpenFile(filePath, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	if !fi.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, fmt.Errorf("path %q is not a regular file", filePath)
	}
	return f, fi, nil
}

// isSafeRelPath validates that relPath is a clean relative POSIX path with no traversal or control chars.
func isSafeRelPath(relPath string) bool {
	if relPath == "" || strings.HasPrefix(relPath, "/") || strings.HasSuffix(relPath, "/") {
		return false
	}
	if strings.ContainsAny(relPath, "\\\x00") {
		return false
	}
	for _, r := range relPath {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	for _, seg := range strings.Split(relPath, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// safeResolveLocalPath joins relPath under localDir and verifies it cannot escape localDir.
func safeResolveLocalPath(localDir, relPath string) (string, error) {
	if !isSafeRelPath(relPath) {
		return "", fmt.Errorf("unsafe relative path %q rejected", relPath)
	}
	cleanRoot := filepath.Clean(localDir)
	target := filepath.Join(cleanRoot, filepath.FromSlash(relPath))
	rel, err := filepath.Rel(cleanRoot, target)
	if err != nil {
		return "", fmt.Errorf("cannot resolve %q under %q: %w", relPath, localDir, err)
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("path traversal rejected for %q", relPath)
	}
	return target, nil
}

// checkNoSymlinkComponents verifies no existing path component of relPath beneath localDir is a symlink.
func checkNoSymlinkComponents(localDir, relPath string) error {
	if !isSafeRelPath(relPath) {
		return fmt.Errorf("unsafe relative path %q rejected", relPath)
	}
	root, err := os.OpenRoot(canonicalDirPath(localDir))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	defer root.Close()

	cur := ""
	for _, seg := range strings.Split(relPath, "/") {
		if cur == "" {
			cur = seg
		} else {
			cur += "/" + seg
		}
		info, err := root.Lstat(cur)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return fmt.Errorf("refusing unsafe path %q: %w", relPath, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing to follow symlink component %q inside local_dir", cur)
		}
	}
	return nil
}

// mkdirAllUnderRoot creates relDir and its parents strictly beneath localDir without following symlinks.
func mkdirAllUnderRoot(localDir, relDir string) error {
	if relDir == "" || relDir == "." {
		return nil
	}
	if !isSafeRelPath(relDir) {
		return fmt.Errorf("unsafe relative directory %q rejected", relDir)
	}
	root, err := os.OpenRoot(canonicalDirPath(localDir))
	if err != nil {
		return err
	}
	defer root.Close()

	cur := ""
	for _, seg := range strings.Split(relDir, "/") {
		if cur == "" {
			cur = seg
		} else {
			cur += "/" + seg
		}
		info, err := root.Lstat(cur)
		if err == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("refusing to traverse symlink %q inside local_dir", cur)
			}
			if !info.IsDir() {
				return fmt.Errorf("path component %q is not a directory", cur)
			}
			continue
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := root.Mkdir(cur, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
	}
	return nil
}

// ComputeSHA256 computes the hex SHA-256 digest of a regular file without following symlinks.
func ComputeSHA256(path string) (string, error) {
	f, _, err := openRegularNoFollow(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// ScanLocalTree walks localDir and returns filtered LocalItem snapshots.
// It resolves a symlinked sync root and fails loudly on unreadable directories
// so an incomplete local scan never triggers false remote deletions.
func ScanLocalTree(localDir string, pathFilter *ignore.PathFilter) (map[string]models.LocalItem, error) {
	items, _, err := scanLocalTreeWithSymlinks(localDir, pathFilter)
	return items, err
}

func scanLocalTreeWithSymlinks(localDir string, pathFilter *ignore.PathFilter) (map[string]models.LocalItem, map[string]struct{}, error) {
	items := make(map[string]models.LocalItem)
	skippedSymlinks := make(map[string]struct{})
	info, err := os.Stat(localDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return items, skippedSymlinks, nil
		}
		return nil, nil, err
	}
	if !info.IsDir() {
		return nil, nil, fmt.Errorf("local sync root %q is not a directory", localDir)
	}

	walkRoot := localDir
	if resolved, err := filepath.EvalSymlinks(localDir); err == nil {
		walkRoot = resolved
	}

	err = filepath.WalkDir(walkRoot, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, os.ErrNotExist) {
				return nil
			}
			// Ignore errors inside paths excluded by ignore/include rules.
			if p != walkRoot {
				if relOS, rerr := filepath.Rel(walkRoot, p); rerr == nil {
					rel := filepath.ToSlash(relOS)
					if !pathFilter.ShouldSync(rel, true) && !pathFilter.ShouldSync(rel, false) {
						if d != nil && d.IsDir() {
							return filepath.SkipDir
						}
						return nil
					}
				}
			}
			return fmt.Errorf("failed to scan local path %s: %w", p, walkErr)
		}
		if p == walkRoot {
			return nil
		}
		relOS, err := filepath.Rel(walkRoot, p)
		if err != nil {
			return err
		}
		rel := filepath.ToSlash(relOS)
		if !d.IsDir() && !d.Type().IsRegular() {
			if pathFilter.ShouldSync(rel, false) || pathFilter.ShouldSync(rel, true) {
				skippedSymlinks[rel] = struct{}{}
			}
			return nil
		}
		if d.IsDir() {
			if !pathFilter.ShouldSync(rel, true) {
				return filepath.SkipDir
			}
			st, err := os.Stat(p)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					return nil
				}
				return err
			}
			items[rel] = models.LocalItem{
				RelPath:  rel,
				ItemType: models.ItemTypeFolder,
				AbsPath:  filepath.Join(localDir, relOS),
				Size:     0,
				Mtime:    float64(st.ModTime().UnixNano()) / 1e9,
			}
			return nil
		}
		if !pathFilter.ShouldSync(rel, false) {
			return nil
		}
		st, err := os.Stat(p)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		items[rel] = models.LocalItem{
			RelPath:  rel,
			ItemType: models.ItemTypeFile,
			AbsPath:  filepath.Join(localDir, relOS),
			Size:     st.Size(),
			Mtime:    float64(st.ModTime().UnixNano()) / 1e9,
		}
		return nil
	})
	return items, skippedSymlinks, err
}

func recordSkippedBaselineSymlinks(baseline map[string]state.SyncRecord, skippedSymlinks map[string]struct{}, result *models.SyncResult) {
	if len(skippedSymlinks) == 0 || len(baseline) == 0 || result == nil {
		return
	}
	var shadowed []string
	for sym := range skippedSymlinks {
		if _, ok := baseline[sym]; ok {
			shadowed = append(shadowed, sym)
			continue
		}
		prefix := sym + "/"
		for rel := range baseline {
			if strings.HasPrefix(rel, prefix) {
				shadowed = append(shadowed, sym)
				break
			}
		}
	}
	sort.Strings(shadowed)
	for _, sym := range shadowed {
		result.Skipped = append(result.Skipped, models.ItemNote{
			RelPath: sym,
			Message: "local path is a symlink or special file; skipping sync for this path and its descendants",
		})
	}
}

func splitStemExt(name string) (stem, ext string) {
	ext = filepath.Ext(name)
	if ext == name || ext == "" {
		return name, ""
	}
	return strings.TrimSuffix(name, ext), ext
}

// encodeTrashPath percent-encodes a filesystem path while preserving '/'.
func encodeTrashPath(absPath string) string {
	parts := strings.Split(absPath, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return strings.Join(parts, "/")
}

// Trash, conflict copies and rollback all require a previously unused destination.
// If the desktop Trash is on another mount, its caller uses the local fallback.
func movePath(src, dst string) error {
	err := unix.Renameat2(unix.AT_FDCWD, src, unix.AT_FDCWD, dst, unix.RENAME_NOREPLACE)
	if !errors.Is(err, unix.EOPNOTSUPP) && !errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.ENOSYS) {
		return err
	}
	// Some filesystems support hard links but lack flagged renames. Link
	// first so an existing destination is protected on those filesystems too.
	if err := os.Link(src, dst); err != nil {
		return err
	}
	return os.Remove(src)
}

// truncateTrashName trims a basename (preserving extension when short) so candidate + suffix
// never exceeds Linux NAME_MAX (255 bytes) and never hangs MoveToLocalTrash on ENAMETOOLONG.
func truncateTrashName(baseName string, isFile bool, maxBytes int) string {
	if len(baseName) <= maxBytes {
		return baseName
	}
	trimUTF8 := func(s string, limit int) string {
		if limit <= 0 {
			return ""
		}
		if len(s) <= limit {
			return s
		}
		n := 0
		for _, r := range s {
			rl := utf8.RuneLen(r)
			if n+rl > limit {
				break
			}
			n += rl
		}
		return s[:n]
	}
	if isFile {
		stem, ext := splitStemExt(baseName)
		if ext != "" && len(ext) <= 32 && maxBytes > len(ext)+8 {
			return trimUTF8(stem, maxBytes-len(ext)) + ext
		}
	}
	return trimUTF8(baseName, maxBytes)
}

// MoveToLocalTrash moves a local file or directory to FreeDesktop Trash (or local fallback trash).
func MoveToLocalTrash(path, localDir string) (string, error) {
	const maxTrashCollisionAttempts = 1000
	xdgData := os.Getenv("XDG_DATA_HOME")
	if xdgData == "" {
		home, _ := os.UserHomeDir()
		xdgData = filepath.Join(home, ".local", "share")
	}
	trashFiles := filepath.Join(xdgData, "Trash", "files")
	trashInfo := filepath.Join(xdgData, "Trash", "info")

	if err := os.MkdirAll(trashFiles, 0o755); err == nil {
		if err2 := os.MkdirAll(trashInfo, 0o755); err2 == nil {
			info, statErr := os.Lstat(path)
			isFile := statErr == nil && !info.IsDir()
			// Leave room for ".<counter>" + ".trashinfo" well under 255-byte NAME_MAX.
			baseName := truncateTrashName(filepath.Base(path), isFile, 200)
			candidate := baseName
			foundSlot := false
			for counter := 1; counter <= maxTrashCollisionAttempts; counter++ {
				_, e1 := os.Lstat(filepath.Join(trashFiles, candidate))
				_, e2 := os.Lstat(filepath.Join(trashInfo, candidate+".trashinfo"))
				if errors.Is(e1, os.ErrNotExist) && errors.Is(e2, os.ErrNotExist) {
					foundSlot = true
					break
				}
				if (e1 != nil && !errors.Is(e1, os.ErrNotExist)) || (e2 != nil && !errors.Is(e2, os.ErrNotExist)) {
					break
				}
				if isFile {
					stem, ext := splitStemExt(baseName)
					candidate = fmt.Sprintf("%s.%d%s", stem, counter, ext)
				} else {
					candidate = fmt.Sprintf("%s.%d", baseName, counter)
				}
			}
			if foundSlot {
				dest := filepath.Join(trashFiles, candidate)
				infoPath := filepath.Join(trashInfo, candidate+".trashinfo")
				absPath, _ := filepath.Abs(path)
				deletionDate := time.Now().Format("2006-01-02T15:04:05")
				infoContent := fmt.Sprintf("[Trash Info]\nPath=%s\nDeletionDate=%s\n", encodeTrashPath(absPath), deletionDate)
				if f, err := os.OpenFile(infoPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600); err == nil {
					_, writeErr := f.WriteString(infoContent)
					closeErr := f.Close()
					if writeErr == nil && closeErr == nil && movePath(path, dest) == nil {
						return dest, nil
					}
					_ = os.Remove(infoPath)
				}
			}
		}
	}

	slog.Warn("FreeDesktop trash failed; falling back to .icloud-sync-trash", "path", path)
	fallbackDir := filepath.Join(localDir, ".icloud-sync-trash", time.Now().UTC().Format("20060102-150405"))
	if err := mkdirAllUnderRoot(localDir, filepath.Join(".icloud-sync-trash", filepath.Base(fallbackDir))); err != nil {
		return "", err
	}
	info, statErr := os.Lstat(path)
	isFile := statErr == nil && !info.IsDir()
	baseName := truncateTrashName(filepath.Base(path), isFile, 200)
	candidate := baseName
	for counter := 1; counter <= maxTrashCollisionAttempts; counter++ {
		dest := filepath.Join(fallbackDir, candidate)
		_, lerr := os.Lstat(dest)
		if errors.Is(lerr, os.ErrNotExist) {
			if err := movePath(path, dest); err != nil {
				return "", err
			}
			return dest, nil
		}
		if lerr != nil {
			return "", lerr
		}
		if isFile {
			stem, ext := splitStemExt(baseName)
			candidate = fmt.Sprintf("%s.%d%s", stem, counter, ext)
		} else {
			candidate = fmt.Sprintf("%s.%d", baseName, counter)
		}
	}
	dest := filepath.Join(fallbackDir, truncateTrashName(baseName, isFile, 160)+"-"+uuid.New().String())
	if err := movePath(path, dest); err != nil {
		return "", err
	}
	return dest, nil
}

// MakeConflictPath generates a unique non-colliding conflict copy path beside localPath,
// staying safely below Linux NAME_MAX (255 bytes) even for 250-byte filenames.
func MakeConflictPath(localPath string) string {
	const maxConflictAttempts = 1000
	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "linux"
	} else {
		host = strings.SplitN(host, ".", 2)[0]
	}
	host = truncateTrashName(host, false, 32)
	stamp := time.Now().UTC().Format("20060102-150405")
	suffix := fmt.Sprintf(".conflict-%s-%s", host, stamp)
	parent := filepath.Dir(localPath)
	baseName := filepath.Base(localPath)

	info, statErr := os.Lstat(localPath)
	if statErr == nil && info.IsDir() {
		// Reserve room for suffix + "-1000" well under 255-byte NAME_MAX.
		maxStem := 240 - len(suffix)
		if maxStem < 16 {
			maxStem = 16
		}
		trimmedBase := truncateTrashName(baseName, false, maxStem)
		base := trimmedBase + suffix
		candidate := filepath.Join(parent, base)
		for idx := 1; idx <= maxConflictAttempts; idx++ {
			_, lerr := os.Lstat(candidate)
			if errors.Is(lerr, os.ErrNotExist) {
				return candidate
			}
			if lerr != nil {
				break
			}
			candidate = filepath.Join(parent, fmt.Sprintf("%s-%d", base, idx))
		}
		return filepath.Join(parent, truncateTrashName(baseName, false, 160)+"-conflict-"+uuid.New().String())
	}

	stem, ext := splitStemExt(baseName)
	if len(ext) > 32 {
		stem = baseName
		ext = ""
	}
	maxStem := 240 - len(suffix) - len(ext)
	if maxStem < 16 {
		maxStem = 16
	}
	trimmedStem := truncateTrashName(stem, false, maxStem)
	base := trimmedStem + suffix
	candidate := filepath.Join(parent, base+ext)
	for idx := 1; idx <= maxConflictAttempts; idx++ {
		_, lerr := os.Lstat(candidate)
		if errors.Is(lerr, os.ErrNotExist) {
			return candidate
		}
		if lerr != nil {
			break
		}
		candidate = filepath.Join(parent, fmt.Sprintf("%s-%d%s", base, idx, ext))
	}
	return filepath.Join(parent, truncateTrashName(stem, false, 140)+"-conflict-"+uuid.New().String()+ext)
}

// SyncLock holds an exclusive flock on sync.lock.
type SyncLock struct {
	f *os.File
}

// AcquireSyncLock acquires an exclusive process lock so daemon and CLI syncs never overlap.
func AcquireSyncLock(lockPath string, blocking bool) (*SyncLock, error) {
	if lockPath == "" {
		lockPath = config.GetLockPath()
	}
	if _, err := config.EnsurePrivateDir(filepath.Dir(lockPath)); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	flags := syscall.LOCK_EX
	if !blocking {
		flags |= syscall.LOCK_NB
	}
	if err := syscall.Flock(int(f.Fd()), flags); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, models.ErrSyncLocked
		}
		return nil, err
	}
	_ = f.Truncate(0)
	_, _ = f.Seek(0, 0)
	_, _ = fmt.Fprintf(f, "%d\n", os.Getpid())
	_ = f.Sync()
	return &SyncLock{f: f}, nil
}

// Release unlocks and closes the lock file.
func (l *SyncLock) Release() {
	if l == nil || l.f == nil {
		return
	}
	_ = syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN)
	_ = l.f.Close()
	l.f = nil
}

// SyncOptions configures a SyncEngine.RunSync pass.
type SyncOptions struct {
	DryRun             bool
	FullScan           bool
	RefreshFolderCache bool
	VerifyContent      bool
	VerifyPaths        map[string]struct{}
	RebindRoot         bool
	Progress           *SyncProgress
	SkipRunRecordOnErr func(error) bool
}

var errRootIdentityChanged = fmt.Errorf("%w: local sync root identity changed", models.ErrICloudSync)

// Engine executes two-way sync cycles between a local directory and a RemoteDriveBackend.
type Engine struct {
	Config config.SyncConfig
	State  *state.Store
	Remote RemoteDriveBackend
}

// New creates a new SyncEngine.
func New(cfg config.SyncConfig, store *state.Store, remote RemoteDriveBackend) *Engine {
	return &Engine{
		Config: cfg,
		State:  store,
		Remote: remote,
	}
}

func nowUnixFloat() float64 {
	return float64(time.Now().UnixNano()) / 1e9
}

func isParallelKind(k models.ActionKind) bool {
	switch k {
	case models.ActionDownload, models.ActionUpload, models.ActionConflictKeepBoth, models.ActionRecordOnly:
		return true
	default:
		return false
	}
}

func canonicalDirPath(dir string) string {
	abs, err := filepath.Abs(dir)
	if err != nil {
		abs = filepath.Clean(dir)
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved
	}
	// Resolve the deepest existing ancestor so non-existent subpaths under symlinked roots still match.
	var tail []string
	cur := abs
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs
		}
		tail = append([]string{filepath.Base(cur)}, tail...)
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			return filepath.Join(append([]string{resolved}, tail...)...)
		}
	}
}

// SyncPathFilter applies the same user rules and internal exclusions to scans and watches.
func SyncPathFilter(cfg config.SyncConfig, stateDBPath string) (*ignore.PathFilter, error) {
	filter, err := ignore.FromLocalDir(cfg.LocalDir, cfg.IgnorePatterns, cfg.IncludeFolders)
	if err != nil {
		return nil, err
	}
	filter.AddExcludedPrefix(".icloud-sync-trash")
	excludeInternalAppDirs(filter, cfg.LocalDir, stateDBPath)
	return filter, nil
}

func excludeInternalAppDirs(pathFilter *ignore.PathFilter, localDir, stateDBPath string) {
	if pathFilter == nil || localDir == "" {
		return
	}
	canonRoot := canonicalDirPath(localDir)
	candidates := []string{
		config.GetStateDir(),
		config.GetSessionDir(),
		config.GetConfigDir(),
	}
	if stateDBPath != "" && stateDBPath != ":memory:" {
		candidates = append(candidates, filepath.Dir(stateDBPath))
	}
	for _, dir := range candidates {
		if dir == "" {
			continue
		}
		for _, resolved := range []string{canonicalDirPath(dir), dir} {
			abs, err := filepath.Abs(resolved)
			if err != nil {
				continue
			}
			rel, err := filepath.Rel(canonRoot, abs)
			if err != nil {
				continue
			}
			if rel == "." {
				pathFilter.AddExcludedPrefix("session")
				pathFilter.AddExcludedPrefix("state.db")
				pathFilter.AddExcludedPrefix("state.db-wal")
				pathFilter.AddExcludedPrefix("state.db-shm")
				pathFilter.AddExcludedPrefix("sync.lock")
				pathFilter.AddExcludedPrefix("config.toml")
				continue
			}
			if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				continue
			}
			pathFilter.AddExcludedPrefix(filepath.ToSlash(rel))
		}
	}
}

func dirFSIdentity(info os.FileInfo) string {
	if info == nil {
		return ""
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st != nil {
		return fmt.Sprintf("%d:%d", st.Dev, st.Ino)
	}
	return ""
}

// persistentDirFSIdentity returns a reboot-stable directory identity suitable for
// persisting in state.db. On Linux filesystems like Btrfs, st_dev is a dynamically
// allocated anonymous device (major=0) that can change across reboots depending on
// mount order, whereas statfs f_fsid is derived from the persistent filesystem UUID
// (and for Btrfs, mixed with the persistent subvolume ID). Falls back to st_dev:st_ino
// when f_fsid is unavailable or zero.
func persistentDirFSIdentity(dirPath string, info os.FileInfo) string {
	if info == nil {
		return ""
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return ""
	}
	var sfs unix.Statfs_t
	if err := unix.Statfs(dirPath, &sfs); err == nil {
		v0, v1 := uint32(sfs.Fsid.Val[0]), uint32(sfs.Fsid.Val[1])
		if v0 != 0 || v1 != 0 {
			return fmt.Sprintf("fsid:%08x%08x:%d", v0, v1, st.Ino)
		}
	}
	return fmt.Sprintf("%d:%d", st.Dev, st.Ino)
}

func parseLegacyDevIno(id string) (uint64, uint64, bool) {
	parts := strings.Split(id, ":")
	if len(parts) != 2 {
		return 0, 0, false
	}
	dev, err1 := strconv.ParseUint(parts[0], 10, 64)
	ino, err2 := strconv.ParseUint(parts[1], 10, 64)
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	return dev, ino, true
}

func verifyBaselineContentMatch(localDir string, baseline map[string]state.SyncRecord) bool {
	hasTrackedFiles := false
	for _, rec := range baseline {
		if rec.ItemType == models.ItemTypeFile {
			hasTrackedFiles = true
			break
		}
	}
	if hasTrackedFiles {
		for rel, rec := range baseline {
			if rec.ItemType != models.ItemTypeFile || !isSafeRelPath(rel) {
				continue
			}
			p := filepath.Join(localDir, filepath.FromSlash(rel))
			fi, lerr := os.Lstat(p)
			if lerr != nil || !fi.Mode().IsRegular() {
				continue
			}
			if rec.LocalSize != nil && fi.Size() != *rec.LocalSize {
				continue
			}
			if rec.LocalSHA256 != nil && *rec.LocalSHA256 != "" {
				sha, shaErr := ComputeSHA256(p)
				if shaErr != nil || sha != *rec.LocalSHA256 {
					continue
				}
			}
			return true
		}
		return false
	}
	genericTop := map[string]bool{"documents": true, "desktop": true, "downloads": true, "pictures": true, "movies": true}
	for rel := range baseline {
		if !isSafeRelPath(rel) {
			continue
		}
		if genericTop[strings.ToLower(rel)] {
			continue
		}
		if fi, lerr := os.Lstat(filepath.Join(localDir, filepath.FromSlash(rel))); lerr == nil && fi.IsDir() {
			return true
		}
	}
	return false
}

// isLegacyAnonDevMigration reports whether recordedDirID is a pre-fsid "dev:ino"
// binding whose anonymous device number (major=0, e.g. Btrfs/ZFS/FUSE) shifted
// across a reboot while keeping the same directory inode and verified baseline content.
func isLegacyAnonDevMigration(recordedDirID, curRuntimeID, localDir string, baseline map[string]state.SyncRecord) bool {
	recDev, recIno, okRec := parseLegacyDevIno(recordedDirID)
	curDev, curIno, okCur := parseLegacyDevIno(curRuntimeID)
	if !okRec || !okCur {
		return false
	}
	if unix.Major(recDev) != 0 || unix.Major(curDev) != 0 {
		return false
	}
	if recIno != curIno {
		return false
	}
	return verifyBaselineContentMatch(localDir, baseline)
}

func verifyRootIdentity(localDir, expectedDirID string) error {
	if expectedDirID == "" {
		return nil
	}
	info, err := os.Stat(localDir)
	if err != nil {
		return fmt.Errorf("%w: local sync root %q became inaccessible during sync: %v", errRootIdentityChanged, localDir, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("%w: local sync root %q is no longer a directory", errRootIdentityChanged, localDir)
	}
	curID := dirFSIdentity(info)
	if curID == "" || curID != expectedDirID {
		return fmt.Errorf(
			"%w: local sync root %q filesystem identity changed mid-sync (%s -> %s); aborting to prevent cloud deletions",
			errRootIdentityChanged, localDir, expectedDirID, curID,
		)
	}
	return nil
}

func (e *Engine) verifyBaselineBinding(localDir string, baseline map[string]state.SyncRecord, opts SyncOptions) (expectedDirID string, needRemoteAccountBind bool, err error) {
	hasBaseline := len(baseline) > 0
	canonDir := canonicalDirPath(localDir)
	appleID := strings.ToLower(strings.TrimSpace(e.Config.AppleID))

	recordedDir, hasDir, err := e.State.GetMeta("sync_local_dir")
	if err != nil {
		return "", false, err
	}
	if hasDir && recordedDir != "" && recordedDir != canonDir && !opts.RebindRoot {
		return "", false, fmt.Errorf(
			"%w: state database %s is bound to local_dir %q, refusing to sync with %q to prevent accidental deletions (run 'icloud-sync sync --rebind-root' to bind this directory while preserving your baseline, or remove state.db to start fresh)",
			models.ErrICloudSync, e.State.DBPath, recordedDir, canonDir,
		)
	}

	recordedDirID, hasDirID, err := e.State.GetMeta("sync_local_dir_id")
	if err != nil {
		return "", false, err
	}

	recordedAppleID, hasApple, err := e.State.GetMeta("sync_apple_id")
	if err != nil {
		return "", false, err
	}
	if hasApple && recordedAppleID != "" && appleID != "" && !strings.EqualFold(recordedAppleID, appleID) {
		return "", false, fmt.Errorf(
			"%w: state database %s is bound to Apple ID %q, refusing to sync with %q",
			models.ErrICloudSync, e.State.DBPath, recordedAppleID, appleID,
		)
	}

	var curRuntimeID, curPersistID string
	if info, statErr := os.Stat(localDir); statErr == nil && info.IsDir() {
		curRuntimeID = dirFSIdentity(info)
		curPersistID = persistentDirFSIdentity(localDir, info)
	} else if hasBaseline || opts.RebindRoot {
		if errors.Is(statErr, os.ErrNotExist) {
			return "", false, fmt.Errorf(
				"%w: local sync root %q does not exist while state database %s tracks existing files; refusing to recreate an empty directory and delete cloud files",
				models.ErrICloudSync, localDir, e.State.DBPath,
			)
		}
		if statErr != nil {
			return "", false, statErr
		}
		return "", false, fmt.Errorf("%w: local sync root %q is not a directory", models.ErrICloudSync, localDir)
	}

	// Guard against missing/unmounted/replaced/unrelated local root when baseline already tracks items!
	if hasBaseline {
		if !opts.RebindRoot {
			if hasDirID && recordedDirID != "" && curPersistID != "" && recordedDirID != curPersistID {
				legacyExactMatch := curRuntimeID != "" && recordedDirID == curRuntimeID
				if !legacyExactMatch && !isLegacyAnonDevMigration(recordedDirID, curRuntimeID, localDir, baseline) {
					return "", false, fmt.Errorf(
						"%w: local sync root %q filesystem identity changed (%s -> %s); refusing to sync an unmounted or replaced directory and delete cloud files (run 'icloud-sync sync --rebind-root' to explicitly bind this directory while preserving your baseline)",
						models.ErrICloudSync, localDir, recordedDirID, curPersistID,
					)
				}
			}
			// Upgrading an existing populated DB without sync_local_dir or sync_local_dir_id: never accept
			// an empty directory or bare shared folder name (like "Documents") as proof of identity.
			if !hasDir || recordedDir == "" || !hasDirID || recordedDirID == "" {
				if !verifyBaselineContentMatch(localDir, baseline) {
					return "", false, fmt.Errorf(
						"%w: state database %s tracks existing files without a bound local_dir identity, and no verified tracked file exists in %q; refusing to bind to an unmounted, unrelated, or empty directory (run 'icloud-sync sync --rebind-root' to explicitly bind this directory while preserving your baseline and pending edits)",
						models.ErrICloudSync, e.State.DBPath, localDir,
					)
				}
			}
		}
		// Upgrading a populated DB without sync_apple_id: defer binding until remote scan proves
		// overlap with the existing baseline so switching to a different empty Apple account never wipes local files.
		if appleID != "" && (!hasApple || recordedAppleID == "") {
			needRemoteAccountBind = true
		}
	}

	if !opts.DryRun {
		if !hasDir || recordedDir == "" || (opts.RebindRoot && recordedDir != canonDir) {
			if err := e.State.SetMeta("sync_local_dir", canonDir); err != nil {
				return "", false, err
			}
		}
		// Always record the accepted persistent root identity before transfers add baseline records,
		// including upgrading legacy dev:ino bindings, recreating an empty sync root (!hasBaseline),
		// or explicitly rebinding (--rebind-root).
		if curPersistID != "" && (!hasDirID || recordedDirID == "" || recordedDirID != curPersistID) {
			if err := e.State.SetMeta("sync_local_dir_id", curPersistID); err != nil {
				return "", false, err
			}
		}
		if !needRemoteAccountBind && appleID != "" && (!hasApple || recordedAppleID == "") {
			if err := e.State.SetMeta("sync_apple_id", appleID); err != nil {
				return "", false, err
			}
		}
	}
	return curRuntimeID, needRemoteAccountBind, nil
}

func (e *Engine) verifyLegacyRemoteAccountOverlap(baseline map[string]state.SyncRecord, remoteItems map[string]models.RemoteItem, dryRun bool) error {
	appleID := strings.ToLower(strings.TrimSpace(e.Config.AppleID))
	if appleID == "" {
		return nil
	}
	knownRemoteIDs := make(map[string]struct{}, len(baseline))
	knownDrivewsIDs := make(map[string]struct{}, len(baseline))
	for _, rec := range baseline {
		if rec.RemoteID != nil && *rec.RemoteID != "" {
			knownRemoteIDs[*rec.RemoteID] = struct{}{}
		}
		if rec.RemoteDrivewsID != nil && *rec.RemoteDrivewsID != "" {
			knownDrivewsIDs[*rec.RemoteDrivewsID] = struct{}{}
		}
	}
	// Require an exact RemoteID or DrivewsID match — never fall back to shared path/file names
	// when upgrading an unbound legacy database, because different Apple accounts share common names.
	matched := false
	for _, rem := range remoteItems {
		if rem.RemoteID != "" {
			if _, ok := knownRemoteIDs[rem.RemoteID]; ok {
				matched = true
				break
			}
		}
		if rem.DrivewsID != "" {
			if _, ok := knownDrivewsIDs[rem.DrivewsID]; ok {
				matched = true
				break
			}
		}
	}
	if !matched {
		return fmt.Errorf(
			"%w: state database %s tracks existing files without a bound Apple ID, and remote account %q has no overlapping items; refusing to bind and delete local files",
			models.ErrICloudSync, e.State.DBPath, appleID,
		)
	}
	if !dryRun {
		if err := e.State.SetMeta("sync_apple_id", appleID); err != nil {
			return err
		}
	}
	return nil
}

// RunSync performs one complete 3-way sync pass.
func (e *Engine) RunSync(ctx context.Context, opts SyncOptions) (res *models.SyncResult, retErr error) {
	startedAt := nowUnixFloat()
	if !opts.DryRun {
		defer func() {
			e.recordRunSummary(startedAt, res, retErr, opts.SkipRunRecordOnErr)
		}()
	}
	localDir := e.Config.LocalDir
	sessionRel, err := filepath.Rel(canonicalDirPath(config.GetSessionDir()), canonicalDirPath(localDir))
	if err != nil {
		return nil, err
	}
	if sessionRel == "." || filepath.IsLocal(sessionRel) {
		return nil, fmt.Errorf("local sync root %q is inside the private iCloud session directory", localDir)
	}

	baseline, err := e.State.GetAll()
	if err != nil {
		return nil, err
	}
	pendingRestores, err := e.State.GetPendingRestores()
	if err != nil {
		return nil, err
	}

	// Only auto-create localDir on a fresh baseline; if baseline already has tracked items,
	// a missing localDir must fail loudly instead of recreating an empty root and deleting remote files.
	if len(baseline) == 0 && !opts.DryRun {
		if err := os.MkdirAll(localDir, 0o755); err != nil {
			return nil, err
		}
	}
	expectedDirID, needRemoteAccountBind, err := e.verifyBaselineBinding(localDir, baseline, opts)
	if err != nil {
		return nil, err
	}

	pathFilter, err := SyncPathFilter(e.Config, e.State.DBPath)
	if err != nil {
		return nil, err
	}
	// Excluded paths are absent from both scans. Keep their durable baseline so
	// re-enabling them still distinguishes one-sided edits from conflicts.
	for rel, rec := range baseline {
		inScope := pathFilter.ShouldSync(rel, rec.ItemType == models.ItemTypeFolder)
		for parent := path.Dir(rel); inScope && parent != "." && parent != "/"; parent = path.Dir(parent) {
			inScope = pathFilter.ShouldSync(parent, true)
		}
		if !inScope {
			delete(baseline, rel)
		}
	}
	filterSig := pathFilter.Signature()
	prevFilterSig, hasFilterSig, err := e.State.GetMeta("filter_signature")
	if err != nil {
		return nil, err
	}
	filterChanged := !hasFilterSig || prevFilterSig != filterSig
	effectiveFullScan := opts.FullScan || opts.RefreshFolderCache || filterChanged

	// If filter rules changed, wipe any existing folder_cache immediately so a partially failed
	// run under temporary filter rules can never leave cached fingerprints that omit cloud files
	// if the user later reverts the filter.
	if filterChanged && !opts.DryRun {
		if err := e.State.ClearFolderCache(); err != nil {
			return nil, err
		}
	}

	var folderCache map[string]state.FolderFingerprint
	if !effectiveFullScan {
		folderCache, err = e.State.GetFolderCache()
		if err != nil {
			return nil, err
		}
		// Never skip a cached folder if any descendant still has a pending restore.
		for p := range pendingRestores {
			for cur := p; ; {
				idx := strings.LastIndexByte(cur, '/')
				if idx <= 0 {
					break
				}
				cur = cur[:idx]
				delete(folderCache, cur)
			}
		}
	} else {
		folderCache = map[string]state.FolderFingerprint{}
	}

	if opts.Progress != nil && opts.Progress.OnPhase != nil {
		opts.Progress.OnPhase("scan_local")
	}
	if err := verifyRootIdentity(localDir, expectedDirID); err != nil {
		return nil, err
	}
	localItems, skippedSymlinks, err := scanLocalTreeWithSymlinks(localDir, pathFilter)
	if err != nil {
		return nil, err
	}
	if err := verifyRootIdentity(localDir, expectedDirID); err != nil {
		return nil, err
	}

	if streaming, ok := e.Remote.(StreamingDriveBackend); ok {
		return e.runStreamingSync(ctx, streaming, localDir, expectedDirID, pathFilter, filterSig, filterChanged, needRemoteAccountBind, baseline, localItems, skippedSymlinks, pendingRestores, folderCache, effectiveFullScan, opts)
	}

	if opts.Progress != nil && opts.Progress.OnPhase != nil {
		opts.Progress.OnPhase("scan_remote")
	}
	listOpts := ListTreeOptions{}
	if opts.Progress != nil {
		listOpts.OnProgress = opts.Progress.OnScanRemote
		listOpts.OnStatus = opts.Progress.OnStatus
	}
	if len(folderCache) > 0 {
		listOpts.FolderCache = folderCache
		listOpts.CachedBaseline = baseline
	}
	remoteItems, err := e.Remote.ListTree(ctx, pathFilter, listOpts)
	if err != nil {
		return nil, err
	}
	if needRemoteAccountBind {
		if err := e.verifyLegacyRemoteAccountOverlap(baseline, remoteItems, opts.DryRun); err != nil {
			return nil, err
		}
	}

	if opts.Progress != nil && opts.Progress.OnPhase != nil {
		opts.Progress.OnPhase("plan")
	}
	verifyContent := opts.FullScan || opts.VerifyContent
	actions := planner.PlanSync(baseline, localItems, remoteItems, planner.Options{
		VerifyContent:   verifyContent,
		VerifyPaths:     opts.VerifyPaths,
		ConflictPolicy:  e.Config.ConflictPolicy,
		DeletePolicy:    e.Config.DeletePolicy,
		HashFn:          func(it *models.LocalItem) (string, error) { return ComputeSHA256(it.AbsPath) },
		SkippedSymlinks: skippedSymlinks,
		PendingRestores: pendingRestores,
	})
	if opts.Progress != nil && opts.Progress.OnPlanReady != nil {
		opts.Progress.OnPlanReady(len(localItems), len(remoteItems), actions)
	}

	result := &models.SyncResult{
		DryRun:         opts.DryRun,
		ActionsPlanned: actions,
	}
	recordSkippedBaselineSymlinks(baseline, skippedSymlinks, result)
	if opts.DryRun {
		return result, nil
	}

	if err := e.executePlan(ctx, actions, baseline, localDir, expectedDirID, result, opts.Progress); err != nil {
		return result, err
	}
	if !filterChanged || len(result.Errors) == 0 {
		shadowedBaseline := collectShadowedBaselinePaths(baseline, skippedSymlinks)
		fps, dirty := collectCacheUpdates(remoteItems, result, skippedSymlinks, shadowedBaseline)
		validFolders := make(map[string]struct{})
		for relPath, item := range remoteItems {
			if item.ItemType == models.ItemTypeFolder {
				validFolders[relPath] = struct{}{}
			}
		}
		sigToCommit := ""
		if len(result.Errors) == 0 {
			sigToCommit = filterSig
		}
		fullContentVerified := verifyContent || len(baseline) == 0
		recFull := (effectiveFullScan || len(folderCache) == 0) && fullContentVerified && len(result.Errors) == 0
		if err := e.State.CommitFolderCacheState(fps, dirty, validFolders, sigToCommit, recFull); err != nil {
			return result, err
		}
	}
	return result, nil
}

type syncUnit struct {
	relPath    string
	estFiles   int
	estBytes   int64
	remoteRoot *models.RemoteItem
}

func (e *Engine) runStreamingSync(
	ctx context.Context,
	streaming StreamingDriveBackend,
	localDir string,
	expectedDirID string,
	pathFilter *ignore.PathFilter,
	filterSig string,
	filterChanged bool,
	needRemoteAccountBind bool,
	baseline map[string]state.SyncRecord,
	localItems map[string]models.LocalItem,
	skippedSymlinks map[string]struct{},
	pendingRestores map[string]struct{},
	folderCache map[string]state.FolderFingerprint,
	effectiveFullScan bool,
	opts SyncOptions,
) (*models.SyncResult, error) {
	if opts.Progress != nil && opts.Progress.OnPhase != nil {
		opts.Progress.OnPhase("scan_remote")
	}

	rootRemote, err := streaming.ListRootEntries(ctx, pathFilter)
	if err != nil {
		return nil, err
	}
	if needRemoteAccountBind {
		if err := e.verifyLegacyRemoteAccountOverlap(baseline, rootRemote, opts.DryRun); err != nil {
			return nil, err
		}
	}

	result := &models.SyncResult{DryRun: opts.DryRun}
	recordSkippedBaselineSymlinks(baseline, skippedSymlinks, result)
	allRemoteFolders := make(map[string]struct{})
	expandedParents := make(map[string]models.RemoteItem)
	shadowedBaselinePaths := collectShadowedBaselinePaths(baseline, skippedSymlinks)
	shadowedRemotePaths := make(map[string]struct{})
	recordShadowed := func(items map[string]models.RemoteItem) {
		if len(skippedSymlinks) == 0 {
			return
		}
		for relPath := range items {
			if isUnderAnyPath(relPath, skippedSymlinks) {
				shadowedRemotePaths[relPath] = struct{}{}
			}
		}
	}
	recordShadowed(rootRemote)
	var deferredCacheRemotes []map[string]models.RemoteItem

	hashFn := func(it *models.LocalItem) (string, error) { return ComputeSHA256(it.AbsPath) }

	// 1. Identify top-level entries that are folders on ANY side (including file<->folder type mismatches).
	// Type-mismatched paths MUST go through the unified subtree planner so PlanSync evaluates the conflict
	// instead of deleting the remote file before the folder pass runs.
	topFolderSet := make(map[string]struct{})
	for k, rec := range baseline {
		if !strings.Contains(k, "/") && rec.ItemType == models.ItemTypeFolder {
			topFolderSet[k] = struct{}{}
		}
	}
	for k, loc := range localItems {
		if !strings.Contains(k, "/") && loc.ItemType == models.ItemTypeFolder {
			topFolderSet[k] = struct{}{}
		}
	}
	for k, rem := range rootRemote {
		if !strings.Contains(k, "/") && rem.ItemType == models.ItemTypeFolder {
			topFolderSet[k] = struct{}{}
			allRemoteFolders[k] = struct{}{}
		}
	}

	// Sync pure root-level files (paths that are NOT folders on any side) immediately.
	rootFilesBase := make(map[string]state.SyncRecord)
	for k, v := range baseline {
		if !strings.Contains(k, "/") && v.ItemType == models.ItemTypeFile {
			if _, isFolderSomewhere := topFolderSet[k]; !isFolderSomewhere {
				rootFilesBase[k] = v
			}
		}
	}
	rootFilesLocal := make(map[string]models.LocalItem)
	for k, v := range localItems {
		if !strings.Contains(k, "/") && v.ItemType == models.ItemTypeFile {
			if _, isFolderSomewhere := topFolderSet[k]; !isFolderSomewhere {
				rootFilesLocal[k] = v
			}
		}
	}
	rootFilesRemote := make(map[string]models.RemoteItem)
	for k, v := range rootRemote {
		if !strings.Contains(k, "/") && v.ItemType == models.ItemTypeFile {
			if _, isFolderSomewhere := topFolderSet[k]; !isFolderSomewhere {
				rootFilesRemote[k] = v
			}
		}
	}
	if len(rootFilesBase) > 0 || len(rootFilesLocal) > 0 || len(rootFilesRemote) > 0 {
		rootActions := planner.PlanSync(rootFilesBase, rootFilesLocal, rootFilesRemote, planner.Options{
			VerifyContent:   opts.FullScan || opts.VerifyContent,
			VerifyPaths:     opts.VerifyPaths,
			ConflictPolicy:  e.Config.ConflictPolicy,
			DeletePolicy:    e.Config.DeletePolicy,
			HashFn:          hashFn,
			SkippedSymlinks: skippedSymlinks,
			PendingRestores: pendingRestores,
		})
		result.ActionsPlanned = append(result.ActionsPlanned, rootActions...)
		if !opts.DryRun && len(rootActions) > 0 {
			if err := e.executePlan(ctx, rootActions, baseline, localDir, expectedDirID, result, opts.Progress); err != nil {
				return result, err
			}
		}
	}

	// 2. Collect top-level folders, expanding huge folders (>= 500 files) by 1 level.
	topFolders := make([]string, 0, len(topFolderSet))
	for k := range topFolderSet {
		topFolders = append(topFolders, k)
	}
	sort.Strings(topFolders)

	var units []syncUnit
	for _, folderName := range topFolders {
		remVal, hasRem := rootRemote[folderName]
		var rem *models.RemoteItem
		if hasRem {
			v := remVal
			rem = &v
		}
		estFiles := 0
		if rem != nil && rem.FileCount != nil {
			estFiles = *rem.FileCount
		}
		cachedFP, hasCached := folderCache[folderName]
		isUnchangedCached := rem != nil && hasCached && FolderFingerprintMatches(*rem, cachedFP)

		locItem, existsLocally := localItems[folderName]
		baseItem, inBaseline := baseline[folderName]
		// Never expand a huge folder that was deleted locally (inBaseline && !existsLocally)
		// or has a type conflict (e.g., local file replacing tracked folder, or baseline was a file),
		// because planning the parent and its children separately loses the parent's keep-both decision.
		canExpand := (!inBaseline && !existsLocally) ||
			(existsLocally && locItem.ItemType == models.ItemTypeFolder && (!inBaseline || baseItem.ItemType == models.ItemTypeFolder))
		if rem != nil && estFiles >= ExpandSubtreeThreshold && !isUnchangedCached && canExpand {
			expandedParents[folderName] = *rem

			parentBase := map[string]state.SyncRecord{}
			if b, ok := baseline[folderName]; ok {
				parentBase[folderName] = b
			}
			parentLocal := map[string]models.LocalItem{}
			if l, ok := localItems[folderName]; ok {
				parentLocal[folderName] = l
			}
			parentActions := planner.PlanSync(parentBase, parentLocal, map[string]models.RemoteItem{folderName: *rem}, planner.Options{
				ConflictPolicy:  e.Config.ConflictPolicy,
				DeletePolicy:    e.Config.DeletePolicy,
				SkippedSymlinks: skippedSymlinks,
				PendingRestores: pendingRestores,
			})
			result.ActionsPlanned = append(result.ActionsPlanned, parentActions...)
			if !opts.DryRun && len(parentActions) > 0 {
				if err := e.executePlan(ctx, parentActions, baseline, localDir, expectedDirID, result, opts.Progress); err != nil {
					return result, err
				}
			}

			directChildren, err := streaming.ListDirectChildren(ctx, folderName, pathFilter)
			if err != nil {
				return result, err
			}
			recordShadowed(directChildren)

			prefix := folderName + "/"
			childFolderSet := make(map[string]struct{})
			for k, v := range directChildren {
				if v.ItemType == models.ItemTypeFolder {
					childFolderSet[k] = struct{}{}
				}
			}
			for k, rec := range baseline {
				if strings.HasPrefix(k, prefix) && !strings.Contains(k[len(prefix):], "/") && rec.ItemType == models.ItemTypeFolder {
					childFolderSet[k] = struct{}{}
				}
			}
			for k, loc := range localItems {
				if strings.HasPrefix(k, prefix) && !strings.Contains(k[len(prefix):], "/") && loc.ItemType == models.ItemTypeFolder {
					childFolderSet[k] = struct{}{}
				}
			}

			// Sync pure direct files (excluding any child path that is a folder on any side).
			dirFilesBase := map[string]state.SyncRecord{}
			for k, v := range baseline {
				if strings.HasPrefix(k, prefix) && !strings.Contains(k[len(prefix):], "/") && v.ItemType == models.ItemTypeFile {
					if _, isFolder := childFolderSet[k]; !isFolder {
						dirFilesBase[k] = v
					}
				}
			}
			dirFilesLocal := map[string]models.LocalItem{}
			for k, v := range localItems {
				if strings.HasPrefix(k, prefix) && !strings.Contains(k[len(prefix):], "/") && v.ItemType == models.ItemTypeFile {
					if _, isFolder := childFolderSet[k]; !isFolder {
						dirFilesLocal[k] = v
					}
				}
			}
			dirFilesRemote := map[string]models.RemoteItem{}
			for k, v := range directChildren {
				if v.ItemType == models.ItemTypeFile {
					if _, isFolder := childFolderSet[k]; !isFolder {
						dirFilesRemote[k] = v
					}
				}
			}
			if len(dirFilesBase) > 0 || len(dirFilesLocal) > 0 || len(dirFilesRemote) > 0 {
				dfActions := planner.PlanSync(dirFilesBase, dirFilesLocal, dirFilesRemote, planner.Options{
					VerifyContent:   opts.FullScan || opts.VerifyContent,
					VerifyPaths:     opts.VerifyPaths,
					ConflictPolicy:  e.Config.ConflictPolicy,
					DeletePolicy:    e.Config.DeletePolicy,
					HashFn:          hashFn,
					SkippedSymlinks: skippedSymlinks,
					PendingRestores: pendingRestores,
				})
				result.ActionsPlanned = append(result.ActionsPlanned, dfActions...)
				if !opts.DryRun && len(dfActions) > 0 {
					if err := e.executePlan(ctx, dfActions, baseline, localDir, expectedDirID, result, opts.Progress); err != nil {
						return result, err
					}
				}
			}

			childFolders := make([]string, 0, len(childFolderSet))
			for k := range childFolderSet {
				childFolders = append(childFolders, k)
			}
			sort.Strings(childFolders)

			for _, childRel := range childFolders {
				var crem *models.RemoteItem
				if cv, ok := directChildren[childRel]; ok {
					v := cv
					crem = &v
					allRemoteFolders[childRel] = struct{}{}
				}
				cFiles := 0
				var cBytes int64
				if crem != nil {
					if crem.FileCount != nil {
						cFiles = *crem.FileCount
					}
					if crem.AssetQuota != nil {
						cBytes = *crem.AssetQuota
					}
				}
				units = append(units, syncUnit{
					relPath:    childRel,
					estFiles:   cFiles,
					estBytes:   cBytes,
					remoteRoot: crem,
				})
			}
		} else {
			var estBytes int64
			if rem != nil && rem.AssetQuota != nil {
				estBytes = *rem.AssetQuota
			}
			units = append(units, syncUnit{
				relPath:    folderName,
				estFiles:   estFiles,
				estBytes:   estBytes,
				remoteRoot: rem,
			})
		}
	}

	// Sort smallest-first so small folders sync & checkpoint within seconds.
	sort.Slice(units, func(i, j int) bool {
		if units[i].estFiles != units[j].estFiles {
			return units[i].estFiles < units[j].estFiles
		}
		if units[i].estBytes != units[j].estBytes {
			return units[i].estBytes < units[j].estBytes
		}
		return strings.ToLower(units[i].relPath) < strings.ToLower(units[j].relPath)
	})

	// Pre-bucket baseline and localItems by unit path in O(N) instead of rescanning full maps per unit.
	unitSet := make(map[string]struct{}, len(units))
	for _, u := range units {
		unitSet[u.relPath] = struct{}{}
	}
	matchUnit := func(rel string) (string, bool) {
		if _, ok := unitSet[rel]; ok {
			return rel, true
		}
		firstSlash := strings.IndexByte(rel, '/')
		if firstSlash < 0 {
			return "", false
		}
		top := rel[:firstSlash]
		if _, ok := unitSet[top]; ok {
			return top, true
		}
		rest := rel[firstSlash+1:]
		if secondSlash := strings.IndexByte(rest, '/'); secondSlash >= 0 {
			top2 := rel[:firstSlash+1+secondSlash]
			if _, ok := unitSet[top2]; ok {
				return top2, true
			}
		}
		return "", false
	}
	baseByUnit := make(map[string]map[string]state.SyncRecord, len(units))
	for k, v := range baseline {
		if uKey, ok := matchUnit(k); ok {
			m := baseByUnit[uKey]
			if m == nil {
				m = make(map[string]state.SyncRecord)
				baseByUnit[uKey] = m
			}
			m[k] = v
		}
	}
	localByUnit := make(map[string]map[string]models.LocalItem, len(units))
	for k, v := range localItems {
		if uKey, ok := matchUnit(k); ok {
			m := localByUnit[uKey]
			if m == nil {
				m = make(map[string]models.LocalItem)
				localByUnit[uKey] = m
			}
			m[k] = v
		}
	}

	totalUnits := len(units)
	for i, unit := range units {
		unitIdx := i + 1
		if opts.Progress != nil && opts.Progress.OnSubtreeStart != nil {
			var estPtr *int
			if unit.remoteRoot != nil && unit.remoteRoot.FileCount != nil {
				v := unit.estFiles
				estPtr = &v
			}
			opts.Progress.OnSubtreeStart(unitIdx, totalUnits, unit.relPath, estPtr)
		}

		subBase := baseByUnit[unit.relPath]
		if subBase == nil {
			subBase = map[string]state.SyncRecord{}
		}
		subLocal := localByUnit[unit.relPath]
		if subLocal == nil {
			subLocal = map[string]models.LocalItem{}
		}

		var subRemote map[string]models.RemoteItem
		if unit.remoteRoot != nil {
			subOpts := ListTreeOptions{}
			if opts.Progress != nil {
				subOpts.OnProgress = opts.Progress.OnScanRemote
				subOpts.OnStatus = opts.Progress.OnStatus
			}
			if len(folderCache) > 0 {
				subOpts.FolderCache = folderCache
				subOpts.CachedBaseline = subBase
			}
			subRemote, err = streaming.ListSubtree(ctx, unit.relPath, pathFilter, subOpts)
			if err != nil {
				return result, err
			}
		} else {
			subRemote = map[string]models.RemoteItem{}
		}

		for k, item := range subRemote {
			if item.ItemType == models.ItemTypeFolder {
				allRemoteFolders[k] = struct{}{}
			}
		}
		recordShadowed(subRemote)

		subActions := planner.PlanSync(subBase, subLocal, subRemote, planner.Options{
			VerifyContent:   opts.FullScan || opts.VerifyContent,
			VerifyPaths:     opts.VerifyPaths,
			ConflictPolicy:  e.Config.ConflictPolicy,
			DeletePolicy:    e.Config.DeletePolicy,
			HashFn:          hashFn,
			SkippedSymlinks: skippedSymlinks,
			PendingRestores: pendingRestores,
		})
		result.ActionsPlanned = append(result.ActionsPlanned, subActions...)

		unitResult := &models.SyncResult{
			DryRun:         opts.DryRun,
			ActionsPlanned: subActions,
		}
		if !opts.DryRun {
			if len(subActions) > 0 {
				execErr := e.executePlan(ctx, subActions, baseline, localDir, expectedDirID, unitResult, opts.Progress)
				result.Merge(unitResult)
				if execErr != nil {
					return result, execErr
				}
			}
			// Never checkpoint folder_cache mid-run while filter rules have changed; defer until
			// the entire run succeeds cleanly and filter_signature is committed.
			if filterChanged {
				if len(unitResult.Errors) == 0 {
					deferredCacheRemotes = append(deferredCacheRemotes, subRemote)
				}
			} else {
				if err := e.checkpointSubtreeCache(subRemote, unitResult, skippedSymlinks, shadowedBaselinePaths, folderCache); err != nil {
					return result, err
				}
			}
		}

		if opts.Progress != nil && opts.Progress.OnSubtreeDone != nil {
			opts.Progress.OnSubtreeDone(unitIdx, totalUnits, unit.relPath, unitResult)
		}
	}

	if opts.DryRun {
		return result, nil
	}

	if !filterChanged || len(result.Errors) == 0 {
		var allFPs []state.FolderFingerprint
		allDirty := make(map[string]struct{})
		mergeUpdates := func(remMap map[string]models.RemoteItem, extra map[string]struct{}) {
			fps, dirty := collectCacheUpdates(remMap, result, skippedSymlinks, extra)
			allFPs = append(allFPs, fps...)
			for k := range dirty {
				allDirty[k] = struct{}{}
			}
		}
		for _, remMap := range deferredCacheRemotes {
			mergeUpdates(remMap, shadowedBaselinePaths)
		}
		if len(expandedParents) > 0 {
			combinedShadowed := make(map[string]struct{}, len(shadowedBaselinePaths)+len(shadowedRemotePaths))
			for k := range shadowedBaselinePaths {
				combinedShadowed[k] = struct{}{}
			}
			for k := range shadowedRemotePaths {
				combinedShadowed[k] = struct{}{}
			}
			mergeUpdates(expandedParents, combinedShadowed)
		}
		sigToCommit := ""
		if len(result.Errors) == 0 {
			sigToCommit = filterSig
		}
		fullContentVerified := opts.FullScan || opts.VerifyContent || len(baseline) == 0
		recFull := (effectiveFullScan || len(folderCache) == 0) && fullContentVerified && len(result.Errors) == 0
		if err := e.State.CommitFolderCacheState(allFPs, allDirty, allRemoteFolders, sigToCommit, recFull); err != nil {
			return result, err
		}
	}

	return result, nil
}

type transferOutcome struct {
	record     *state.SyncRecord
	uploaded   string
	downloaded string
	conflict   *models.ConflictRecord
	skipped    *models.ItemNote
}

func isFatalActionError(ctx context.Context, err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, errRootIdentityChanged) ||
		errors.Is(err, models.ErrAuthRequired) ||
		errors.Is(err, models.ErrRateLimited) {
		return true
	}
	return ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded))
}

const (
	stateBatchFlushCount    = 64
	stateBatchFlushInterval = time.Second
)

type pendingBatchItem struct {
	relPath string
	apply   func(result *models.SyncResult)
}

type stateBatcher struct {
	store     *state.Store
	result    *models.SyncResult
	pending   state.SyncBatch
	items     []pendingBatchItem
	count     int
	lastFlush time.Time
}

func newStateBatcher(store *state.Store, result *models.SyncResult) *stateBatcher {
	return &stateBatcher{
		store:     store,
		result:    result,
		lastFlush: time.Now(),
	}
}

func (b *stateBatcher) addUpsert(rec state.SyncRecord, apply func(*models.SyncResult)) error {
	b.pending.Upserts = append(b.pending.Upserts, rec)
	b.items = append(b.items, pendingBatchItem{relPath: rec.RelPath, apply: apply})
	b.count++
	if b.count >= stateBatchFlushCount || time.Since(b.lastFlush) >= stateBatchFlushInterval {
		return b.flush()
	}
	return nil
}

func (b *stateBatcher) addDelete(relPath string, apply func(*models.SyncResult)) error {
	b.pending.DeletePaths = append(b.pending.DeletePaths, relPath)
	b.items = append(b.items, pendingBatchItem{relPath: relPath, apply: apply})
	b.count++
	if b.count >= stateBatchFlushCount || time.Since(b.lastFlush) >= stateBatchFlushInterval {
		return b.flush()
	}
	return nil
}

func (b *stateBatcher) flush() error {
	if b.pending.IsEmpty() {
		return nil
	}
	batch := b.pending
	items := b.items
	b.pending = state.SyncBatch{}
	b.items = nil
	b.count = 0
	b.lastFlush = time.Now()
	if err := b.store.CommitSyncBatch(batch); err != nil {
		for _, item := range items {
			slog.Error("failed to persist baseline record", "path", item.relPath, "err", err)
			b.result.Errors = append(b.result.Errors, models.ItemNote{
				RelPath: item.relPath,
				Message: fmt.Sprintf("failed to persist baseline record: %v", err),
			})
		}
		return err
	}
	for _, item := range items {
		if item.apply != nil {
			item.apply(b.result)
		}
	}
	return nil
}

func (e *Engine) executePlan(
	ctx context.Context,
	actions []models.SyncAction,
	baseline map[string]state.SyncRecord,
	localDir string,
	expectedDirID string,
	result *models.SyncResult,
	progress *SyncProgress,
) error {
	maxBytes := e.Config.MaxFileSizeBytes()
	total := len(actions)
	completed := 0
	batcher := newStateBatcher(e.State, result)
	flushBatch := func() {
		_ = batcher.flush()
	}
	defer flushBatch()

	var phaseMkdirs, phaseTransfers, phaseDeletes []models.SyncAction
	for _, a := range actions {
		switch {
		case a.Kind == models.ActionMkdirLocal || a.Kind == models.ActionMkdirRemote ||
			(a.Kind == models.ActionConflictKeepBoth && a.ItemType == models.ItemTypeFolder):
			phaseMkdirs = append(phaseMkdirs, a)
		case isParallelKind(a.Kind):
			phaseTransfers = append(phaseTransfers, a)
		default:
			phaseDeletes = append(phaseDeletes, a)
		}
	}

	// Phase 1: Create parent directories sequentially shallowest-first.
	for _, action := range phaseMkdirs {
		if err := ctx.Err(); err != nil {
			return err
		}
		completed++
		if progress != nil && progress.OnActionStart != nil {
			progress.OnActionStart(completed, total, action)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		err := e.executeAction(ctx, action, baseline, localDir, expectedDirID, maxBytes, batcher, result)
		if err != nil {
			if isFatalActionError(ctx, err) {
				return err
			}
			slog.Error("sync action failed", "action", action.Kind, "path", action.RelPath, "err", err)
			result.Errors = append(result.Errors, models.ItemNote{RelPath: action.RelPath, Message: err.Error()})
		}
		if progress != nil && progress.OnActionDone != nil {
			progress.OnActionDone(completed, total, action, err)
		}
	}
	flushBatch()

	// Phase 2: Run file transfers in parallel (SQLite commits stay on caller goroutine).
	workers := e.Config.TransferWorkers
	if workers < 1 {
		workers = 1
	}
	if workers == 1 || len(phaseTransfers) <= 1 {
		for _, action := range phaseTransfers {
			if err := ctx.Err(); err != nil {
				return err
			}
			completed++
			if progress != nil && progress.OnActionStart != nil {
				progress.OnActionStart(completed, total, action)
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			outcome, err := e.runTransferIO(ctx, action, baseline, localDir, expectedDirID, maxBytes)
			if err != nil {
				if isFatalActionError(ctx, err) {
					return err
				}
				slog.Error("sync action failed", "action", action.Kind, "path", action.RelPath, "err", err)
				result.Errors = append(result.Errors, models.ItemNote{RelPath: action.RelPath, Message: err.Error()})
			} else {
				if vErr := verifyRootIdentity(localDir, expectedDirID); vErr != nil {
					return vErr
				}
				err = e.commitTransferOutcome(outcome, batcher, result)
			}
			if progress != nil && progress.OnActionDone != nil {
				progress.OnActionDone(completed, total, action, err)
			}
		}
	} else {
		type jobResult struct {
			action  models.SyncAction
			outcome transferOutcome
			err     error
		}
		poolCtx, cancelPool := context.WithCancel(ctx)
		defer cancelPool()
		jobs := make(chan models.SyncAction)
		results := make(chan jobResult, workers*2)
		var wg sync.WaitGroup
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for act := range jobs {
					if poolCtx.Err() != nil {
						continue
					}
					out, err := e.runTransferIO(poolCtx, act, baseline, localDir, expectedDirID, maxBytes)
					results <- jobResult{action: act, outcome: out, err: err}
				}
			}()
		}

		go func() {
			started := completed
			for _, act := range phaseTransfers {
				if poolCtx.Err() != nil {
					break
				}
				started++
				if progress != nil && progress.OnActionStart != nil {
					progress.OnActionStart(started, total, act)
				}
				select {
				case jobs <- act:
				case <-poolCtx.Done():
				}
			}
			close(jobs)
			wg.Wait()
			close(results)
		}()

		var abortErr error
		for jr := range results {
			completed++
			doneErr := jr.err
			if doneErr != nil {
				if errors.Is(doneErr, errRootIdentityChanged) {
					abortErr = doneErr
					cancelPool()
					continue
				}
				if errors.Is(doneErr, models.ErrAuthRequired) || errors.Is(doneErr, models.ErrRateLimited) {
					if abortErr == nil {
						abortErr = doneErr
					}
					cancelPool()
					continue
				}
				if abortErr != nil || (poolCtx.Err() != nil && (errors.Is(doneErr, context.Canceled) || errors.Is(doneErr, context.DeadlineExceeded))) {
					continue
				}
				slog.Error("sync action failed", "action", jr.action.Kind, "path", jr.action.RelPath, "err", doneErr)
				result.Errors = append(result.Errors, models.ItemNote{RelPath: jr.action.RelPath, Message: doneErr.Error()})
			} else {
				// Never commit if root identity changed; on auth/rate-limit aborts, drain and commit
				// already-completed in-flight worker outcomes after verifying root identity.
				if errors.Is(abortErr, errRootIdentityChanged) {
					continue
				}
				if vErr := verifyRootIdentity(localDir, expectedDirID); vErr != nil {
					abortErr = vErr
					cancelPool()
					continue
				}
				doneErr = e.commitTransferOutcome(jr.outcome, batcher, result)
			}
			if progress != nil && progress.OnActionDone != nil {
				progress.OnActionDone(completed, total, jr.action, doneErr)
			}
		}
		if abortErr != nil {
			return abortErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	flushBatch()

	// Phase 3: Execute deletions sequentially deepest-first.
	// Build a runtime set of ancestor folders whose descendants were skipped, errored, or preserved
	// so we never recursively delete a remote folder containing an active or skipped item.
	protectedRemoteFolders := make(map[string]struct{})
	markAncestors := func(p string) {
		for {
			idx := strings.LastIndex(p, "/")
			if idx <= 0 {
				return
			}
			p = p[:idx]
			protectedRemoteFolders[p] = struct{}{}
		}
	}
	for _, n := range result.Skipped {
		markAncestors(n.RelPath)
	}
	for _, n := range result.Errors {
		markAncestors(n.RelPath)
	}
	for _, p := range result.Uploaded {
		markAncestors(p)
	}
	for _, p := range result.Downloaded {
		markAncestors(p)
	}
	for _, p := range result.MkdirRemote {
		markAncestors(p)
	}
	for _, c := range result.Conflicts {
		markAncestors(c.OriginalPath)
	}

	for _, action := range phaseDeletes {
		if err := ctx.Err(); err != nil {
			return err
		}
		completed++
		if progress != nil && progress.OnActionStart != nil {
			progress.OnActionStart(completed, total, action)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if action.Kind == models.ActionDeleteRemote && action.ItemType == models.ItemTypeFolder {
			if _, protected := protectedRemoteFolders[action.RelPath]; protected {
				result.Skipped = append(result.Skipped, models.ItemNote{
					RelPath: action.RelPath,
					Message: "remote folder has preserved/skipped/errored descendant; skipping delete",
				})
				markAncestors(action.RelPath)
				if progress != nil && progress.OnActionDone != nil {
					progress.OnActionDone(completed, total, action, nil)
				}
				continue
			}
		}
		skippedBefore := len(result.Skipped)
		err := e.executeAction(ctx, action, baseline, localDir, expectedDirID, maxBytes, batcher, result)
		if err != nil {
			if isFatalActionError(ctx, err) {
				return err
			}
			slog.Error("sync action failed", "action", action.Kind, "path", action.RelPath, "err", err)
			result.Errors = append(result.Errors, models.ItemNote{RelPath: action.RelPath, Message: err.Error()})
			markAncestors(action.RelPath)
		} else if len(result.Skipped) > skippedBefore {
			markAncestors(action.RelPath)
		}
		if progress != nil && progress.OnActionDone != nil {
			progress.OnActionDone(completed, total, action, err)
		}
	}
	return ctx.Err()
}

var errUploadExceedsMaxSize = errors.New("local upload exceeds max_file_size_mb")

// stageUploadSnapshot opens relPath through a root FD verified against expectedDirID and copies
// + SHA-256 hashes the exact bytes into an isolated temp snapshot so a concurrent root swap or
// path replacement can never cause an unrelated file to be uploaded to iCloud Drive.
func stageUploadSnapshot(localDir, relPath, expectedDirID string, maxBytes *int64) (snapPath string, stBefore os.FileInfo, shaHex string, err error) {
	root, err := os.OpenRoot(localDir)
	if err != nil {
		return "", nil, "", err
	}
	defer root.Close()

	if expectedDirID != "" {
		rootInfo, statErr := root.Stat(".")
		if statErr != nil {
			return "", nil, "", fmt.Errorf("%w: cannot stat pinned sync root %q: %v", errRootIdentityChanged, localDir, statErr)
		}
		if curID := dirFSIdentity(rootInfo); curID == "" || curID != expectedDirID {
			return "", nil, "", fmt.Errorf(
				"%w: local sync root %q filesystem identity changed mid-sync (%s -> %s); aborting upload",
				errRootIdentityChanged, localDir, expectedDirID, curID,
			)
		}
	}

	relOS := filepath.FromSlash(relPath)
	stLstat, err := root.Lstat(relOS)
	if err != nil {
		return "", nil, "", err
	}
	if !stLstat.Mode().IsRegular() {
		return "", nil, "", fmt.Errorf("refusing to upload non-regular file %q", relPath)
	}
	if maxBytes != nil && stLstat.Size() > *maxBytes {
		return "", stLstat, "", errUploadExceedsMaxSize
	}

	src, err := root.OpenFile(relOS, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return "", nil, "", err
	}
	defer src.Close()

	stBefore, err = src.Stat()
	if err != nil {
		return "", nil, "", err
	}
	if !stBefore.Mode().IsRegular() || !os.SameFile(stLstat, stBefore) {
		return "", nil, "", fmt.Errorf("upload source %q changed during open", relPath)
	}
	if maxBytes != nil && stBefore.Size() > *maxBytes {
		return "", stBefore, "", errUploadExceedsMaxSize
	}

	snap, err := os.CreateTemp("", "icloud-sync-upload-*")
	if err != nil {
		return "", nil, "", err
	}
	snapPath = snap.Name()
	cleanup := func() {
		_ = snap.Close()
		_ = os.Remove(snapPath)
	}

	h := sha256.New()
	var reader io.Reader = src
	if maxBytes != nil {
		reader = io.LimitReader(src, *maxBytes+1)
	}
	written, copyErr := io.Copy(io.MultiWriter(snap, h), reader)
	if copyErr != nil {
		cleanup()
		return "", nil, "", copyErr
	}
	if maxBytes != nil && written > *maxBytes {
		cleanup()
		return "", stBefore, "", errUploadExceedsMaxSize
	}
	stAfter, err := src.Stat()
	if err != nil {
		cleanup()
		return "", nil, "", err
	}
	if written != stBefore.Size() || stAfter.Size() != written || !stBefore.ModTime().Equal(stAfter.ModTime()) {
		cleanup()
		return "", nil, "", fmt.Errorf("upload source %q changed during snapshot", relPath)
	}
	if err := snap.Close(); err != nil {
		_ = os.Remove(snapPath)
		return "", nil, "", err
	}
	if !stBefore.ModTime().IsZero() {
		mt := stBefore.ModTime()
		_ = os.Chtimes(snapPath, mt, mt)
	}
	return snapPath, stBefore, hex.EncodeToString(h.Sum(nil)), nil
}

func (e *Engine) runTransferIO(
	ctx context.Context,
	action models.SyncAction,
	baseline map[string]state.SyncRecord,
	localDir string,
	expectedDirID string,
	maxBytes *int64,
) (transferOutcome, error) {
	if err := ctx.Err(); err != nil {
		return transferOutcome{}, err
	}
	if err := verifyRootIdentity(localDir, expectedDirID); err != nil {
		return transferOutcome{}, err
	}
	relPath := action.RelPath
	if _, err := safeResolveLocalPath(localDir, relPath); err != nil {
		return transferOutcome{}, err
	}
	if err := checkNoSymlinkComponents(localDir, relPath); err != nil {
		return transferOutcome{}, err
	}
	parentRel := path.Dir(relPath)
	baseName := path.Base(relPath)

	switch action.Kind {
	case models.ActionDownload:
		if action.RemoteItem == nil {
			return transferOutcome{}, fmt.Errorf("missing remote item for download %s", relPath)
		}
		if maxBytes != nil && action.RemoteItem.Size > *maxBytes {
			return transferOutcome{
				skipped: &models.ItemNote{
					RelPath: relPath,
					Message: fmt.Sprintf("remote size %d exceeds max_file_size_mb", action.RemoteItem.Size),
				},
			}, nil
		}
		parentFD, parentSt, err := openVerifiedDirFD(localDir, expectedDirID, parentRel, true)
		if err != nil {
			return transferOutcome{}, err
		}
		defer unix.Close(parentFD)

		// Capture expected local SHA-256 through the verified parent FD before downloading so even
		// a same-size, preserved-mtime edit made between scan and commit (or during transfer) is
		// preserved as a conflict copy.
		expectedSHA := ""
		if action.LocalItem != nil {
			if e.Config.ConflictPolicy != config.ConflictPreferRemote {
				if baseRec, ok := baseline[relPath]; ok && baseRec.LocalSHA256 != nil && *baseRec.LocalSHA256 != "" {
					expectedSHA = *baseRec.LocalSHA256
				}
			}
			if expectedSHA == "" {
				preSHA, shaErr := computeSHA256At(parentFD, baseName)
				if shaErr != nil && !errors.Is(shaErr, os.ErrNotExist) {
					return transferOutcome{}, fmt.Errorf("cannot verify local file checksum before download for %q: %w", relPath, shaErr)
				}
				expectedSHA = preSHA
			}
		}

		// Stage the download directly inside the verified parent directory FD (never resolving
		// localDir paths during download) and capture stat + SHA-256 from the staged FD before publish.
		tmpFile, tmpName, stagedSt, stagedSHA, err := stageDownloadToDirFD(ctx, e.Remote, *action.RemoteItem, parentFD, maxBytes)
		if err != nil {
			return transferOutcome{}, err
		}

		// Re-verify root identity and that parentRel still resolves through non-symlink components
		// to the exact same pinned parent directory inode immediately before publication.
		if err := verifyPinnedDirFD(localDir, expectedDirID, parentRel, parentSt); err != nil {
			_ = tmpFile.Close()
			_ = unlinkAt(parentFD, tmpName)
			return transferOutcome{}, err
		}

		// Re-check destination AFTER transfer completes using FD-rooted atomic no-clobber placement
		// so a file created or edited locally during download is preserved as a conflict copy and
		// publication can never escape the verified sync root.
		conflictRec, err := commitDownloadedFileAt(parentFD, tmpFile, tmpName, baseName, parentRel, relPath, action.LocalItem, expectedSHA)
		if err != nil {
			_ = unlinkAt(parentFD, tmpName)
			return transferOutcome{}, err
		}
		rec := buildRecord(relPath, models.ItemTypeFile, *action.RemoteItem, stagedSt, &stagedSHA)
		if conflictRec != nil {
			return transferOutcome{record: &rec, conflict: conflictRec}, nil
		}
		return transferOutcome{record: &rec, downloaded: relPath}, nil

	case models.ActionUpload:
		if action.LocalItem == nil {
			return transferOutcome{}, fmt.Errorf("missing local item for upload %s", relPath)
		}
		// Pin the upload source to a verified root FD and snapshot + hash the exact bytes so a
		// concurrent root swap or edit can never send an unrelated file or falsely mark newer bytes synced.
		snapPath, stBefore, shaBefore, err := stageUploadSnapshot(localDir, relPath, expectedDirID, maxBytes)
		if err != nil {
			if errors.Is(err, errUploadExceedsMaxSize) {
				size := int64(0)
				if stBefore != nil {
					size = stBefore.Size()
				}
				return transferOutcome{
					skipped: &models.ItemNote{
						RelPath: relPath,
						Message: fmt.Sprintf("local size %d exceeds max_file_size_mb", size),
					},
				}, nil
			}
			return transferOutcome{}, err
		}
		defer os.Remove(snapPath)

		// When replacing an existing untracked remote file (e.g. initial sync or rebuilt baseline
		// under prefer-local), verify content equality before uploading so identical cloud documents
		// are not moved to Trash and recreated with a new remote ID. Use a private 0700 temp dir
		// so neither the verification download nor the downloader's staging file is exposed in /tmp.
		if action.RemoteItem != nil {
			if _, inBaseline := baseline[relPath]; !inBaseline && stBefore.Size() == action.RemoteItem.Size {
				verifyDir, mkErr := os.MkdirTemp("", "icloud-sync-verify-*")
				if mkErr != nil {
					return transferOutcome{}, fmt.Errorf("cannot create private verification directory for %q: %w", relPath, mkErr)
				}
				if chErr := os.Chmod(verifyDir, 0o700); chErr != nil {
					_ = os.RemoveAll(verifyDir)
					return transferOutcome{}, fmt.Errorf("cannot secure verification directory for %q: %w", relPath, chErr)
				}
				tmpPath := filepath.Join(verifyDir, "verify-file")
				dlCtx := WithMaxDownloadBytes(ctx, maxBytes)
				if err := e.Remote.DownloadFile(dlCtx, *action.RemoteItem, tmpPath); err != nil {
					_ = os.RemoveAll(verifyDir)
					return transferOutcome{}, fmt.Errorf("cannot verify remote content before replacing %q: %w", relPath, err)
				}
				remoteSHA, err := ComputeSHA256(tmpPath)
				_ = os.RemoveAll(verifyDir)
				if err != nil {
					return transferOutcome{}, err
				}
				if remoteSHA == shaBefore {
					rec := buildRecord(relPath, models.ItemTypeFile, *action.RemoteItem, stBefore, &shaBefore)
					return transferOutcome{record: &rec}, nil
				}
			}
		}
		if err := verifyRootIdentity(localDir, expectedDirID); err != nil {
			return transferOutcome{}, err
		}
		rem, err := e.Remote.UploadFile(ctx, relPath, snapPath, action.RemoteItem)
		if err != nil {
			return transferOutcome{}, err
		}
		rec := buildRecord(relPath, models.ItemTypeFile, rem, stBefore, &shaBefore)
		return transferOutcome{record: &rec, uploaded: relPath}, nil

	case models.ActionConflictKeepBoth:
		if action.RemoteItem == nil {
			return transferOutcome{}, fmt.Errorf("missing remote item for conflict %s", relPath)
		}
		if action.RemoteItem.ItemType != models.ItemTypeFolder && maxBytes != nil && action.RemoteItem.Size > *maxBytes {
			return transferOutcome{
				skipped: &models.ItemNote{
					RelPath: relPath,
					Message: fmt.Sprintf("remote size %d exceeds max_file_size_mb", action.RemoteItem.Size),
				},
			}, nil
		}

		parentFD, parentSt, err := openVerifiedDirFD(localDir, expectedDirID, parentRel, true)
		if err != nil {
			return transferOutcome{}, err
		}
		defer unix.Close(parentFD)

		if action.RemoteItem.ItemType == models.ItemTypeFolder {
			conflictRel := ""
			movedName := ""
			if st, statErr := lstatAt(parentFD, baseName); statErr == nil {
				if statIsSymlink(st) {
					return transferOutcome{}, fmt.Errorf("refusing to move symlink %q during conflict", relPath)
				}
				rec, conflictName, perr := preserveExistingAt(parentFD, baseName, parentRel, relPath, statIsDir(st))
				if perr != nil {
					return transferOutcome{}, perr
				}
				movedName = conflictName
				conflictRel = rec.ConflictCopy
			} else if !errors.Is(statErr, os.ErrNotExist) {
				return transferOutcome{}, statErr
			}
			if mkErr := unix.Mkdirat(parentFD, baseName, 0o755); mkErr != nil && !errors.Is(mkErr, unix.EEXIST) {
				if movedName != "" {
					_ = moveAtNoReplace(parentFD, movedName, baseName)
				}
				return transferOutcome{}, mkErr
			}
			if err := verifyPinnedDirFD(localDir, expectedDirID, parentRel, parentSt); err != nil {
				return transferOutcome{}, err
			}
			dirFD, openErr := unix.Openat(parentFD, baseName, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
			if openErr != nil {
				return transferOutcome{}, openErr
			}
			dirFile := os.NewFile(uintptr(dirFD), baseName)
			st, statErr := dirFile.Stat()
			_ = dirFile.Close()
			if statErr != nil {
				return transferOutcome{}, statErr
			}
			rec := buildRecord(relPath, models.ItemTypeFolder, *action.RemoteItem, st, nil)
			return transferOutcome{
				record:   &rec,
				conflict: &models.ConflictRecord{OriginalPath: relPath, ConflictCopy: conflictRel},
			}, nil
		}

		// Remote is a file: stage and verify download inside the verified parent FD BEFORE
		// moving baseName aside so a failed download never leaves the local path absent and
		// publication never escapes the verified sync tree.
		tmpFile, tmpName, stagedSt, stagedSHA, err := stageDownloadToDirFD(ctx, e.Remote, *action.RemoteItem, parentFD, maxBytes)
		if err != nil {
			return transferOutcome{}, err
		}

		if err := verifyPinnedDirFD(localDir, expectedDirID, parentRel, parentSt); err != nil {
			_ = tmpFile.Close()
			_ = unlinkAt(parentFD, tmpName)
			return transferOutcome{}, err
		}

		conflictRel := ""
		movedName := ""
		if st, statErr := lstatAt(parentFD, baseName); statErr == nil {
			if statIsSymlink(st) {
				_ = tmpFile.Close()
				_ = unlinkAt(parentFD, tmpName)
				return transferOutcome{}, fmt.Errorf("refusing to move symlink %q during conflict", relPath)
			}
			// Content-verified deduplication: if local is a regular file with the exact same
			// SHA-256 as the downloaded remote copy, record the shared baseline without creating
			// a duplicate .conflict-* copy.
			if statIsRegular(st) {
				if existingFile, fi, openErr := openRegularAt(parentFD, baseName); openErr == nil {
					h := sha256.New()
					_, copyErr := io.Copy(h, existingFile)
					_ = existingFile.Close()
					if copyErr == nil {
						localSHA := hex.EncodeToString(h.Sum(nil))
						if localSHA == stagedSHA {
							_ = tmpFile.Close()
							_ = unlinkAt(parentFD, tmpName)
							rec := buildRecord(relPath, models.ItemTypeFile, *action.RemoteItem, fi, &localSHA)
							return transferOutcome{record: &rec}, nil
						}
					}
				}
			}
			rec, conflictName, perr := preserveExistingAt(parentFD, baseName, parentRel, relPath, statIsDir(st))
			if perr != nil {
				_ = tmpFile.Close()
				_ = unlinkAt(parentFD, tmpName)
				return transferOutcome{}, perr
			}
			movedName = conflictName
			conflictRel = rec.ConflictCopy
		} else if !errors.Is(statErr, os.ErrNotExist) {
			_ = tmpFile.Close()
			_ = unlinkAt(parentFD, tmpName)
			return transferOutcome{}, statErr
		}

		if _, err := commitDownloadedFileAt(parentFD, tmpFile, tmpName, baseName, parentRel, relPath, nil, ""); err != nil {
			_ = unlinkAt(parentFD, tmpName)
			if movedName != "" {
				_ = moveAtNoReplace(parentFD, movedName, baseName)
			}
			return transferOutcome{}, err
		}
		rec := buildRecord(relPath, models.ItemTypeFile, *action.RemoteItem, stagedSt, &stagedSHA)
		return transferOutcome{
			record:   &rec,
			conflict: &models.ConflictRecord{OriginalPath: relPath, ConflictCopy: conflictRel},
		}, nil

	case models.ActionRecordOnly:
		if action.RemoteItem == nil {
			return transferOutcome{}, fmt.Errorf("missing remote item for record_only %s", relPath)
		}
		parentFD, _, err := openVerifiedDirFD(localDir, expectedDirID, parentRel, false)
		if err != nil {
			return transferOutcome{}, fmt.Errorf("cannot record_only local item %q: %w", relPath, err)
		}
		defer unix.Close(parentFD)

		rawSt, err := lstatAt(parentFD, baseName)
		if err != nil {
			return transferOutcome{}, fmt.Errorf("cannot record_only missing local item %q: %w", relPath, err)
		}
		if statIsSymlink(rawSt) {
			return transferOutcome{}, fmt.Errorf("refusing to record_only symlink %q", relPath)
		}
		if (action.ItemType == models.ItemTypeFolder) != statIsDir(rawSt) {
			return transferOutcome{}, fmt.Errorf("cannot record_only type-mismatched local item %q", relPath)
		}
		var st os.FileInfo
		var shaPtr *string
		if action.ItemType == models.ItemTypeFile {
			f, fi, openErr := openRegularAt(parentFD, baseName)
			if openErr != nil {
				return transferOutcome{}, fmt.Errorf("cannot open local file for record_only %q: %w", relPath, openErr)
			}
			h := sha256.New()
			_, copyErr := io.Copy(h, f)
			_ = f.Close()
			if copyErr != nil {
				return transferOutcome{}, fmt.Errorf("cannot compute checksum for record_only %q: %w", relPath, copyErr)
			}
			sha := hex.EncodeToString(h.Sum(nil))
			if action.ExpectedLocalSHA256 != "" && sha != action.ExpectedLocalSHA256 {
				return transferOutcome{}, fmt.Errorf("local file %q changed before pending restore could be verified", relPath)
			}
			st = fi
			shaPtr = &sha
		} else {
			dirFD, openErr := unix.Openat(parentFD, baseName, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
			if openErr != nil {
				return transferOutcome{}, fmt.Errorf("cannot open local folder for record_only %q: %w", relPath, openErr)
			}
			dirFile := os.NewFile(uintptr(dirFD), baseName)
			fi, statErr := dirFile.Stat()
			_ = dirFile.Close()
			if statErr != nil {
				return transferOutcome{}, fmt.Errorf("cannot stat local folder for record_only %q: %w", relPath, statErr)
			}
			st = fi
		}
		rec := buildRecord(relPath, action.ItemType, *action.RemoteItem, st, shaPtr)
		return transferOutcome{record: &rec}, nil

	default:
		return transferOutcome{}, fmt.Errorf("unsupported transfer action: %s", action.Kind)
	}
}

func (e *Engine) commitTransferOutcome(outcome transferOutcome, batcher *stateBatcher, result *models.SyncResult) error {
	applyOutcome := func(r *models.SyncResult) {
		if outcome.uploaded != "" {
			r.Uploaded = append(r.Uploaded, outcome.uploaded)
		}
		if outcome.downloaded != "" {
			r.Downloaded = append(r.Downloaded, outcome.downloaded)
		}
		if outcome.conflict != nil {
			r.Conflicts = append(r.Conflicts, *outcome.conflict)
		}
		if outcome.skipped != nil {
			r.Skipped = append(r.Skipped, *outcome.skipped)
		}
	}
	if outcome.record != nil {
		return batcher.addUpsert(*outcome.record, applyOutcome)
	}
	applyOutcome(result)
	return nil
}

func (e *Engine) executeAction(
	ctx context.Context,
	action models.SyncAction,
	baseline map[string]state.SyncRecord,
	localDir string,
	expectedDirID string,
	maxBytes *int64,
	batcher *stateBatcher,
	result *models.SyncResult,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	relPath := action.RelPath
	if action.Kind == models.ActionForgetBaseline {
		return batcher.addDelete(relPath, nil)
	}
	localPath, err := safeResolveLocalPath(localDir, relPath)
	if err != nil {
		return err
	}

	switch action.Kind {
	case models.ActionMkdirLocal:
		if action.RemoteItem == nil {
			return fmt.Errorf("missing remote item for mkdir_local %s", relPath)
		}
		dirFD, _, err := openVerifiedDirFD(localDir, expectedDirID, relPath, true)
		if err != nil {
			return err
		}
		dirFile := os.NewFile(uintptr(dirFD), relPath)
		st, statErr := dirFile.Stat()
		_ = dirFile.Close()
		if statErr != nil {
			return statErr
		}
		if err := verifyRootIdentity(localDir, expectedDirID); err != nil {
			return err
		}
		return batcher.addUpsert(buildRecord(relPath, models.ItemTypeFolder, *action.RemoteItem, st, nil), func(r *models.SyncResult) {
			r.MkdirLocal = append(r.MkdirLocal, relPath)
		})

	case models.ActionMkdirRemote:
		rem, err := e.Remote.Mkdir(ctx, relPath)
		if err != nil {
			return err
		}
		var st os.FileInfo
		if fi, err := os.Lstat(localPath); err == nil && fi.Mode()&os.ModeSymlink == 0 {
			st = fi
		}
		return batcher.addUpsert(buildRecord(relPath, models.ItemTypeFolder, rem, st, nil), func(r *models.SyncResult) {
			r.MkdirRemote = append(r.MkdirRemote, relPath)
		})

	case models.ActionDeleteLocal:
		if err := verifyRootIdentity(localDir, expectedDirID); err != nil {
			return err
		}
		if err := checkNoSymlinkComponents(localDir, relPath); err != nil {
			return err
		}
		if info, err := os.Lstat(localPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		} else if err == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("refusing to delete symlink %q", relPath)
			}
			if info.IsDir() {
				entries, err := os.ReadDir(localPath)
				if err != nil {
					return err
				}
				if len(entries) > 0 {
					result.Skipped = append(result.Skipped, models.ItemNote{
						RelPath: relPath,
						Message: "local directory not empty; skipping delete",
					})
					return nil
				}
				if e.Config.DeletePolicy == config.DeleteTrash {
					if _, err := MoveToLocalTrash(localPath, localDir); err != nil {
						return err
					}
				} else if err := os.Remove(localPath); err != nil {
					return err
				}
			} else {
				if !info.Mode().IsRegular() {
					return fmt.Errorf("refusing to delete special file %q", relPath)
				}
				// Revalidate file against both scan snapshot AND baseline SHA-256 so even a
				// same-size, preserved-mtime edit made after scan is never deleted.
				if action.LocalItem != nil {
					curMtime := float64(info.ModTime().UnixNano()) / 1e9
					if info.Size() != action.LocalItem.Size || math.Abs(curMtime-action.LocalItem.Mtime) > planner.LocalMtimeToleranceSeconds {
						result.Skipped = append(result.Skipped, models.ItemNote{
							RelPath: relPath,
							Message: "local file modified after scan; skipping delete",
						})
						return nil
					}
				}
				if baseRec, ok := baseline[relPath]; ok && baseRec.LocalSHA256 != nil && *baseRec.LocalSHA256 != "" {
					curSHA, shaErr := ComputeSHA256(localPath)
					if shaErr != nil {
						return fmt.Errorf("cannot verify local file checksum before delete: %w", shaErr)
					}
					if curSHA != *baseRec.LocalSHA256 {
						result.Skipped = append(result.Skipped, models.ItemNote{
							RelPath: relPath,
							Message: "local file content hash changed after scan; skipping delete",
						})
						return nil
					}
				}
				if e.Config.DeletePolicy == config.DeleteTrash {
					if _, err := MoveToLocalTrash(localPath, localDir); err != nil {
						return err
					}
				} else if err := os.Remove(localPath); err != nil {
					return err
				}
			}
		}
		return batcher.addDelete(relPath, func(r *models.SyncResult) {
			r.DeletedLocal = append(r.DeletedLocal, relPath)
		})

	case models.ActionDeleteRemote:
		if action.RemoteItem == nil {
			return fmt.Errorf("missing remote item for delete_remote %s", relPath)
		}
		if err := verifyRootIdentity(localDir, expectedDirID); err != nil {
			return err
		}
		// Recheck immediately before remote deletion that the local path is still absent so a
		// file restored or recreated after ScanLocalTree is never deleted from iCloud Drive.
		if _, statErr := os.Lstat(localPath); statErr == nil {
			result.Skipped = append(result.Skipped, models.ItemNote{
				RelPath: relPath,
				Message: "local path reappeared since scan; skipping remote deletion",
			})
			return nil
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return fmt.Errorf("cannot verify local path %q is absent before remote deletion: %w", relPath, statErr)
		}
		useTrash := e.Config.DeletePolicy == config.DeleteTrash
		if err := e.Remote.Delete(ctx, *action.RemoteItem, useTrash); err != nil {
			if errors.Is(err, models.ErrRemoteFolderNotEmpty) || errors.Is(err, models.ErrRemoteChanged) {
				result.Skipped = append(result.Skipped, models.ItemNote{
					RelPath: relPath,
					Message: err.Error(),
				})
				return nil
			}
			return err
		}
		return batcher.addDelete(relPath, func(r *models.SyncResult) {
			r.DeletedRemote = append(r.DeletedRemote, relPath)
		})

	default:
		if action.Kind == models.ActionConflictKeepBoth && action.RemoteItem != nil && action.RemoteItem.ItemType == models.ItemTypeFolder {
			prefix := relPath + "/"
			var descendants []string
			for k := range baseline {
				if strings.HasPrefix(k, prefix) {
					descendants = append(descendants, k)
				}
			}
			if len(descendants) > 0 {
				if err := e.State.AddPendingRestores(descendants); err != nil {
					return fmt.Errorf("failed to persist pending child restorations for %q: %w", relPath, err)
				}
			}
		}
		out, err := e.runTransferIO(ctx, action, baseline, localDir, expectedDirID, maxBytes)
		if err != nil {
			return err
		}
		if err := verifyRootIdentity(localDir, expectedDirID); err != nil {
			return err
		}
		return e.commitTransferOutcome(out, batcher, result)
	}
}

func buildRecord(
	relPath string,
	itemType models.ItemType,
	remote models.RemoteItem,
	localStat os.FileInfo,
	sha256Digest *string,
) state.SyncRecord {
	remID := remote.RemoteID
	remWsid := remote.DrivewsID
	remMtime := remote.Mtime
	remSize := remote.Size
	var localMtime *float64
	var localSize int64
	if localStat != nil {
		mt := float64(localStat.ModTime().UnixNano()) / 1e9
		localMtime = &mt
		if itemType == models.ItemTypeFile {
			localSize = localStat.Size()
		}
	}
	return state.SyncRecord{
		RelPath:         relPath,
		ItemType:        itemType,
		RemoteID:        &remID,
		RemoteDrivewsID: &remWsid,
		RemoteETag:      remote.ETag,
		RemoteMtime:     &remMtime,
		RemoteSize:      &remSize,
		LocalMtime:      localMtime,
		LocalSize:       &localSize,
		LocalSHA256:     sha256Digest,
		LastSyncedAt:    nowUnixFloat(),
	}
}

func isUnderAnyPath(relPath string, prefixes map[string]struct{}) bool {
	if len(prefixes) == 0 {
		return false
	}
	if _, ok := prefixes[relPath]; ok {
		return true
	}
	for cur := relPath; ; {
		idx := strings.LastIndexByte(cur, '/')
		if idx <= 0 {
			break
		}
		cur = cur[:idx]
		if _, ok := prefixes[cur]; ok {
			return true
		}
	}
	return false
}

func collectShadowedBaselinePaths(baseline map[string]state.SyncRecord, skippedSymlinks map[string]struct{}) map[string]struct{} {
	out := make(map[string]struct{})
	if len(skippedSymlinks) == 0 || len(baseline) == 0 {
		return out
	}
	for rel := range baseline {
		if isUnderAnyPath(rel, skippedSymlinks) {
			out[rel] = struct{}{}
		}
	}
	return out
}

func pathHasAncestorInRemote(relPath string, remoteItems map[string]models.RemoteItem) bool {
	if _, ok := remoteItems[relPath]; ok {
		return true
	}
	for cur := relPath; ; {
		idx := strings.LastIndexByte(cur, '/')
		if idx <= 0 {
			return false
		}
		cur = cur[:idx]
		if _, ok := remoteItems[cur]; ok {
			return true
		}
	}
}

func collectCacheUpdates(remoteItems map[string]models.RemoteItem, result *models.SyncResult, skippedSymlinks map[string]struct{}, shadowedPaths map[string]struct{}) ([]state.FolderFingerprint, map[string]struct{}) {
	now := nowUnixFloat()
	var fps []state.FolderFingerprint
	for relPath, item := range remoteItems {
		if item.ItemType != models.ItemTypeFolder {
			continue
		}
		if item.ETag != nil && item.DirectChildrenCount != nil && item.FileCount != nil && item.AssetQuota != nil {
			fps = append(fps, state.FolderFingerprint{
				RelPath:             relPath,
				DrivewsID:           item.DrivewsID,
				ETag:                item.ETag,
				DirectChildrenCount: item.DirectChildrenCount,
				FileCount:           item.FileCount,
				AssetQuota:          item.AssetQuota,
				CachedAt:            now,
			})
		}
	}

	dirty := make(map[string]struct{})
	for _, p := range result.Uploaded {
		dirty[p] = struct{}{}
	}
	for _, p := range result.MkdirRemote {
		dirty[p] = struct{}{}
	}
	for _, p := range result.DeletedRemote {
		dirty[p] = struct{}{}
	}
	for _, n := range result.Errors {
		dirty[n.RelPath] = struct{}{}
	}
	for _, n := range result.Skipped {
		dirty[n.RelPath] = struct{}{}
	}
	// Invalidate any folder containing a symlink-shadowed baseline entry (even if its remote copy
	// was deleted) or a symlink-shadowed remote entry; unrelated/ignored symlinks stay clean.
	for p := range shadowedPaths {
		if pathHasAncestorInRemote(p, remoteItems) {
			dirty[p] = struct{}{}
		}
	}
	if len(skippedSymlinks) > 0 {
		for relPath := range remoteItems {
			if isUnderAnyPath(relPath, skippedSymlinks) {
				dirty[relPath] = struct{}{}
			}
		}
	}
	return fps, dirty
}

func folderFingerprintEqual(a, b state.FolderFingerprint) bool {
	return a.DrivewsID == b.DrivewsID &&
		a.ETag != nil && b.ETag != nil && *a.ETag == *b.ETag &&
		a.DirectChildrenCount != nil && b.DirectChildrenCount != nil && *a.DirectChildrenCount == *b.DirectChildrenCount &&
		a.FileCount != nil && b.FileCount != nil && *a.FileCount == *b.FileCount &&
		a.AssetQuota != nil && b.AssetQuota != nil && *a.AssetQuota == *b.AssetQuota
}

func (e *Engine) checkpointSubtreeCache(remoteItems map[string]models.RemoteItem, result *models.SyncResult, skippedSymlinks map[string]struct{}, shadowedPaths map[string]struct{}, existingCache map[string]state.FolderFingerprint) error {
	fps, dirty := collectCacheUpdates(remoteItems, result, skippedSymlinks, shadowedPaths)
	if len(existingCache) > 0 && len(fps) > 0 {
		changed := fps[:0]
		for _, fp := range fps {
			if prev, ok := existingCache[fp.RelPath]; ok && folderFingerprintEqual(fp, prev) {
				continue
			}
			changed = append(changed, fp)
		}
		fps = changed
	}
	if len(fps) == 0 && len(dirty) == 0 {
		return nil
	}
	if err := e.State.UpdateFolderCache(fps, dirty); err != nil {
		return err
	}
	if existingCache != nil {
		for _, fp := range fps {
			existingCache[fp.RelPath] = fp
		}
		for p := range dirty {
			trimmed := strings.Trim(p, "/")
			parts := strings.Split(trimmed, "/")
			for i := 1; i <= len(parts); i++ {
				delete(existingCache, strings.Join(parts[:i], "/"))
			}
		}
	}
	return nil
}

func (e *Engine) recordRunSummary(startedAt float64, result *models.SyncResult, runErr error, skipRunRecordOnErr func(error) bool) {
	if result == nil {
		result = &models.SyncResult{}
	}
	status := "ok"
	errCount := len(result.Errors)
	var errParts []string
	if runErr != nil {
		if errors.Is(runErr, models.ErrAuthRequired) {
			status = "auth_required"
		} else {
			status = "error"
		}
		errCount++
		errParts = append(errParts, runErr.Error())
	}
	if status == "ok" && len(result.Errors) > 0 {
		status = "error"
	}
	limit := len(result.Errors)
	if limit > 5 {
		limit = 5
	}
	for _, item := range result.Errors[:limit] {
		errParts = append(errParts, fmt.Sprintf("%s: %s", item.RelPath, item.Message))
	}
	finishedAt := nowUnixFloat()
	skipRunRecord := runErr != nil && len(result.Errors) == 0 && skipRunRecordOnErr != nil && skipRunRecordOnErr(runErr)
	if !skipRunRecord {
		_ = e.State.RecordRun(state.SyncRunInfo{
			StartedAt:     startedAt,
			FinishedAt:    finishedAt,
			Status:        status,
			Uploaded:      len(result.Uploaded),
			Downloaded:    len(result.Downloaded),
			DeletedLocal:  len(result.DeletedLocal),
			DeletedRemote: len(result.DeletedRemote),
			Conflicts:     len(result.Conflicts),
			Errors:        errCount,
			Message:       strings.Join(errParts, "; "),
		})
	}

	events := make([]state.SyncEvent, 0,
		len(result.Uploaded)+len(result.Downloaded)+
			len(result.DeletedLocal)+len(result.DeletedRemote)+
			len(result.MkdirLocal)+len(result.MkdirRemote)+
			len(result.Conflicts)+len(result.Errors),
	)
	for _, p := range result.Uploaded {
		events = append(events, state.SyncEvent{OccurredAt: finishedAt, Action: "uploaded", RelPath: p})
	}
	for _, p := range result.Downloaded {
		events = append(events, state.SyncEvent{OccurredAt: finishedAt, Action: "downloaded", RelPath: p})
	}
	for _, p := range result.DeletedLocal {
		events = append(events, state.SyncEvent{OccurredAt: finishedAt, Action: "deleted_local", RelPath: p})
	}
	for _, p := range result.DeletedRemote {
		events = append(events, state.SyncEvent{OccurredAt: finishedAt, Action: "deleted_remote", RelPath: p})
	}
	for _, p := range result.MkdirLocal {
		events = append(events, state.SyncEvent{OccurredAt: finishedAt, Action: "mkdir_local", RelPath: p})
	}
	for _, p := range result.MkdirRemote {
		events = append(events, state.SyncEvent{OccurredAt: finishedAt, Action: "mkdir_remote", RelPath: p})
	}
	for _, c := range result.Conflicts {
		events = append(events, state.SyncEvent{
			OccurredAt: finishedAt,
			Action:     "conflict",
			RelPath:    c.OriginalPath,
			Detail:     c.ConflictCopy,
		})
	}
	for _, item := range result.Errors {
		events = append(events, state.SyncEvent{
			OccurredAt: finishedAt,
			Action:     "error",
			RelPath:    item.RelPath,
			Detail:     item.Message,
		})
	}
	if len(events) > 0 {
		_ = e.State.RecordEvents(events)
	}
}
