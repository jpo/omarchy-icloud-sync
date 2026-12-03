package planner

import (
	"math"
	"sort"
	"strings"

	"github.com/jpo/icloud-sync/internal/config"
	"github.com/jpo/icloud-sync/internal/models"
	"github.com/jpo/icloud-sync/internal/state"
)

const (
	MtimeToleranceSeconds      = 2.0
	LocalMtimeToleranceSeconds = 1e-4
)

// HashFunc computes the SHA-256 hex digest of a local file on demand.
type HashFunc func(local *models.LocalItem) (string, error)

// Options configures 3-way sync planning.
type Options struct {
	ConflictPolicy  config.ConflictPolicy
	DeletePolicy    config.DeletePolicy
	HashFn          HashFunc
	SkippedSymlinks map[string]struct{}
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

func localChanged(local *models.LocalItem, base state.SyncRecord, hashFn HashFunc) bool {
	if local.ItemType != base.ItemType {
		return true
	}
	if local.ItemType == models.ItemTypeFolder {
		return false
	}
	if base.LocalSize == nil || local.Size != *base.LocalSize {
		return true
	}
	if base.LocalMtime == nil || math.Abs(local.Mtime-*base.LocalMtime) > LocalMtimeToleranceSeconds {
		if hashFn != nil && base.LocalSHA256 != nil && *base.LocalSHA256 != "" {
			if digest, err := hashFn(local); err == nil {
				return digest != *base.LocalSHA256
			}
		}
		return true
	}
	// Racy-mtime guard: if the file's mtime is within the coarse-tick window of LastSyncedAt,
	// confirm content via SHA-256 so same-size edits right after a sync are never missed.
	if hashFn != nil && base.LocalSHA256 != nil && *base.LocalSHA256 != "" &&
		base.LastSyncedAt > 0 && math.Abs(local.Mtime-base.LastSyncedAt) <= MtimeToleranceSeconds {
		if digest, err := hashFn(local); err == nil {
			return digest != *base.LocalSHA256
		}
	}
	return false
}

func remoteChanged(remote *models.RemoteItem, base state.SyncRecord) bool {
	if remote.ItemType != base.ItemType {
		return true
	}
	if remote.ItemType == models.ItemTypeFolder {
		return false
	}
	if base.RemoteID != nil && *base.RemoteID != "" && remote.RemoteID != *base.RemoteID {
		return true
	}
	if remote.ETag != nil && *remote.ETag != "" && base.RemoteETag != nil && *base.RemoteETag != "" {
		if *remote.ETag != *base.RemoteETag {
			return true
		}
		return base.RemoteSize != nil && remote.Size != *base.RemoteSize
	}
	if base.RemoteSize == nil || remote.Size != *base.RemoteSize {
		return true
	}
	return base.RemoteMtime == nil || math.Abs(remote.Mtime-*base.RemoteMtime) > MtimeToleranceSeconds
}

type sortKey struct {
	phase int
	order int
	path  string
}

func actionSortKey(a models.SyncAction) sortKey {
	depth := strings.Count(a.RelPath, "/")
	switch a.Kind {
	case models.ActionMkdirLocal, models.ActionMkdirRemote:
		return sortKey{0, depth, a.RelPath}
	case models.ActionConflictKeepBoth:
		if a.ItemType == models.ItemTypeFolder {
			// Folder-creating type conflicts must sort before nested child mkdirs (phase 0, shallowest-first).
			return sortKey{0, depth, a.RelPath}
		}
		return sortKey{1, depth, a.RelPath}
	case models.ActionDownload, models.ActionUpload, models.ActionRecordOnly:
		return sortKey{1, depth, a.RelPath}
	case models.ActionDeleteLocal, models.ActionDeleteRemote:
		// Delete files before folders at the same depth, deepest paths first.
		typeOrder := 1
		if a.ItemType == models.ItemTypeFile {
			typeOrder = 0
		}
		return sortKey{2, -(depth*2 - typeOrder), a.RelPath}
	default:
		return sortKey{3, depth, a.RelPath}
	}
}

func resolveFileConflict(
	relPath string,
	local *models.LocalItem,
	remote *models.RemoteItem,
	policy config.ConflictPolicy,
	reason string,
) models.SyncAction {
	switch policy {
	case config.ConflictPreferLocal:
		return models.SyncAction{
			Kind:       models.ActionUpload,
			RelPath:    relPath,
			ItemType:   models.ItemTypeFile,
			Reason:     reason + " (prefer-local)",
			LocalItem:  local,
			RemoteItem: remote,
		}
	case config.ConflictPreferRemote:
		return models.SyncAction{
			Kind:       models.ActionDownload,
			RelPath:    relPath,
			ItemType:   models.ItemTypeFile,
			Reason:     reason + " (prefer-remote)",
			LocalItem:  local,
			RemoteItem: remote,
		}
	default:
		return models.SyncAction{
			Kind:       models.ActionConflictKeepBoth,
			RelPath:    relPath,
			ItemType:   models.ItemTypeFile,
			Reason:     reason + " (keep-both)",
			LocalItem:  local,
			RemoteItem: remote,
		}
	}
}

// PlanSync computes an ordered list of SyncActions via deterministic 3-way comparison.
func PlanSync(
	baseline map[string]state.SyncRecord,
	localItems map[string]models.LocalItem,
	remoteItems map[string]models.RemoteItem,
	opts Options,
) []models.SyncAction {
	if opts.ConflictPolicy == "" {
		opts.ConflictPolicy = config.ConflictKeepBoth
	}
	if opts.DeletePolicy == "" {
		opts.DeletePolicy = config.DeleteTrash
	}

	pathSet := make(map[string]struct{}, len(baseline)+len(localItems)+len(remoteItems))
	for k := range baseline {
		pathSet[k] = struct{}{}
	}
	for k := range localItems {
		pathSet[k] = struct{}{}
	}
	for k := range remoteItems {
		pathSet[k] = struct{}{}
	}

	allPaths := make([]string, 0, len(pathSet))
	for k := range pathSet {
		allPaths = append(allPaths, k)
	}
	sort.Strings(allPaths)

	var actions []models.SyncAction
	for _, relPath := range allPaths {
		base, hasBase := baseline[relPath]
		locVal, hasLocal := localItems[relPath]
		remVal, hasRemote := remoteItems[relPath]

		var local *models.LocalItem
		if hasLocal {
			v := locVal
			local = &v
		}
		var remote *models.RemoteItem
		if hasRemote {
			v := remVal
			remote = &v
		}

		// Case 1: Untracked path (not in baseline)
		if !hasBase {
			if local != nil && remote == nil {
				kind := models.ActionUpload
				if local.ItemType == models.ItemTypeFolder {
					kind = models.ActionMkdirRemote
				}
				actions = append(actions, models.SyncAction{
					Kind:      kind,
					RelPath:   relPath,
					ItemType:  local.ItemType,
					Reason:    "new local item",
					LocalItem: local,
				})
			} else if remote != nil && local == nil {
				kind := models.ActionDownload
				if remote.ItemType == models.ItemTypeFolder {
					kind = models.ActionMkdirLocal
				}
				actions = append(actions, models.SyncAction{
					Kind:       kind,
					RelPath:    relPath,
					ItemType:   remote.ItemType,
					Reason:     "new remote item",
					RemoteItem: remote,
				})
			} else if local != nil && remote != nil {
				if local.ItemType == models.ItemTypeFolder && remote.ItemType == models.ItemTypeFolder {
					actions = append(actions, models.SyncAction{
						Kind:       models.ActionRecordOnly,
						RelPath:    relPath,
						ItemType:   models.ItemTypeFolder,
						Reason:     "folder exists on both sides",
						LocalItem:  local,
						RemoteItem: remote,
					})
				} else if local.ItemType == models.ItemTypeFile && remote.ItemType == models.ItemTypeFile {
					// Remote listings do not expose a content hash, so equal size + close mtime cannot
					// prove identical contents on initial sync. Route through the configured conflict
					// policy; keep-both and prefer-local verify exact SHA-256 against a staged download
					// and deduplicate without creating a conflict copy or replacing the cloud document
					// if bytes actually match.
					actions = append(actions, resolveFileConflict(
						relPath, local, remote, opts.ConflictPolicy,
						"both sides have untracked file; content verification required",
					))
				} else if local.ItemType == models.ItemTypeFile && remote.ItemType == models.ItemTypeFolder {
					actions = append(actions, models.SyncAction{
						Kind:       models.ActionConflictKeepBoth,
						RelPath:    relPath,
						ItemType:   models.ItemTypeFolder,
						Reason:     "type mismatch: local file vs remote folder",
						LocalItem:  local,
						RemoteItem: remote,
					})
				} else {
					actions = append(actions, models.SyncAction{
						Kind:       models.ActionConflictKeepBoth,
						RelPath:    relPath,
						ItemType:   models.ItemTypeFile,
						Reason:     "type mismatch: local folder vs remote file",
						LocalItem:  local,
						RemoteItem: remote,
					})
				}
			}
			continue
		}

		// Case 2: Both deleted since baseline
		if local == nil && remote == nil {
			actions = append(actions, models.SyncAction{
				Kind:     models.ActionForgetBaseline,
				RelPath:  relPath,
				ItemType: base.ItemType,
				Reason:   "deleted on both sides",
			})
			continue
		}

		// Case 3: Deleted locally, still present remotely
		if local == nil && remote != nil {
			if remoteChanged(remote, base) {
				kind := models.ActionDownload
				if remote.ItemType == models.ItemTypeFolder {
					kind = models.ActionMkdirLocal
				}
				actions = append(actions, models.SyncAction{
					Kind:       kind,
					RelPath:    relPath,
					ItemType:   remote.ItemType,
					Reason:     "deleted locally but modified remotely; preserving remote",
					RemoteItem: remote,
				})
			} else if opts.DeletePolicy != config.DeleteIgnore && !remote.IsAppLibrary && !isUnderAnyPath(relPath, opts.SkippedSymlinks) {
				actions = append(actions, models.SyncAction{
					Kind:       models.ActionDeleteRemote,
					RelPath:    relPath,
					ItemType:   remote.ItemType,
					Reason:     "deleted locally",
					RemoteItem: remote,
				})
			}
			continue
		}

		// Case 4: Deleted remotely, still present locally
		if remote == nil && local != nil {
			if localChanged(local, base, opts.HashFn) {
				kind := models.ActionUpload
				if local.ItemType == models.ItemTypeFolder {
					kind = models.ActionMkdirRemote
				}
				actions = append(actions, models.SyncAction{
					Kind:      kind,
					RelPath:   relPath,
					ItemType:  local.ItemType,
					Reason:    "deleted remotely but modified locally; preserving local",
					LocalItem: local,
				})
			} else if opts.DeletePolicy != config.DeleteIgnore {
				actions = append(actions, models.SyncAction{
					Kind:      models.ActionDeleteLocal,
					RelPath:   relPath,
					ItemType:  local.ItemType,
					Reason:    "deleted remotely",
					LocalItem: local,
				})
			}
			continue
		}

		// Case 5: Present on both sides AND in baseline
		lChanged := localChanged(local, base, opts.HashFn)
		rChanged := remoteChanged(remote, base)

		if !lChanged && !rChanged {
			continue
		}

		if lChanged && !rChanged {
			if local.ItemType == models.ItemTypeFile && remote.ItemType == models.ItemTypeFile {
				actions = append(actions, models.SyncAction{
					Kind:       models.ActionUpload,
					RelPath:    relPath,
					ItemType:   models.ItemTypeFile,
					Reason:     "modified locally",
					LocalItem:  local,
					RemoteItem: remote,
				})
			} else if local.ItemType != remote.ItemType {
				actions = append(actions, models.SyncAction{
					Kind:       models.ActionConflictKeepBoth,
					RelPath:    relPath,
					ItemType:   remote.ItemType,
					Reason:     "local type changed",
					LocalItem:  local,
					RemoteItem: remote,
				})
			}
			continue
		}

		if rChanged && !lChanged {
			if local.ItemType == models.ItemTypeFile && remote.ItemType == models.ItemTypeFile {
				actions = append(actions, models.SyncAction{
					Kind:       models.ActionDownload,
					RelPath:    relPath,
					ItemType:   models.ItemTypeFile,
					Reason:     "modified remotely",
					LocalItem:  local,
					RemoteItem: remote,
				})
			} else if local.ItemType != remote.ItemType {
				actions = append(actions, models.SyncAction{
					Kind:       models.ActionConflictKeepBoth,
					RelPath:    relPath,
					ItemType:   remote.ItemType,
					Reason:     "remote type changed",
					LocalItem:  local,
					RemoteItem: remote,
				})
			}
			continue
		}

		// Both changed -> conflict
		if local.ItemType == models.ItemTypeFile && remote.ItemType == models.ItemTypeFile {
			actions = append(actions, resolveFileConflict(
				relPath, local, remote, opts.ConflictPolicy,
				"modified on both local and remote",
			))
		} else {
			actions = append(actions, models.SyncAction{
				Kind:       models.ActionConflictKeepBoth,
				RelPath:    relPath,
				ItemType:   remote.ItemType,
				Reason:     "conflicting type change on both sides",
				LocalItem:  local,
				RemoteItem: remote,
			})
		}
	}

	actions = suppressUnsafeFolderDeletes(actions, allPaths, localItems, remoteItems)

	sort.Slice(actions, func(i, j int) bool {
		ki, kj := actionSortKey(actions[i]), actionSortKey(actions[j])
		if ki.phase != kj.phase {
			return ki.phase < kj.phase
		}
		if ki.order != kj.order {
			return ki.order < kj.order
		}
		return ki.path < kj.path
	})
	return actions
}

func markAncestors(relPath string, dst map[string]struct{}) {
	for {
		idx := strings.LastIndex(relPath, "/")
		if idx <= 0 {
			return
		}
		relPath = relPath[:idx]
		dst[relPath] = struct{}{}
	}
}

// suppressUnsafeFolderDeletes prevents deleting a parent folder when any descendant
// is being preserved, uploaded, downloaded, or kept untouched on that side.
func suppressUnsafeFolderDeletes(
	actions []models.SyncAction,
	allPaths []string,
	localItems map[string]models.LocalItem,
	remoteItems map[string]models.RemoteItem,
) []models.SyncAction {
	actionByPath := make(map[string]models.ActionKind, len(actions))
	for _, a := range actions {
		actionByPath[a.RelPath] = a.Kind
	}

	keepRemoteFolder := make(map[string]struct{})
	keepLocalFolder := make(map[string]struct{})

	for _, p := range allPaths {
		kind, hasAction := actionByPath[p]
		_, hasRemote := remoteItems[p]
		_, hasLocal := localItems[p]

		// Any path that exists remotely and is not being deleted remotely, OR is being written to remote,
		// requires all of its ancestor folders on remote to survive.
		if (hasRemote && (!hasAction || kind != models.ActionDeleteRemote)) ||
			kind == models.ActionUpload ||
			kind == models.ActionMkdirRemote ||
			kind == models.ActionDownload ||
			kind == models.ActionMkdirLocal ||
			kind == models.ActionConflictKeepBoth ||
			kind == models.ActionRecordOnly {
			markAncestors(p, keepRemoteFolder)
		}

		// Any path that exists locally and is not being deleted locally, OR is being written locally,
		// requires all of its ancestor folders locally to survive.
		if (hasLocal && (!hasAction || kind != models.ActionDeleteLocal)) ||
			kind == models.ActionDownload ||
			kind == models.ActionMkdirLocal ||
			kind == models.ActionConflictKeepBoth {
			markAncestors(p, keepLocalFolder)
		}
	}

	// Track local folders being moved aside by a keep-both conflict (either local folder vs
	// remote file, OR both sides replaced a tracked file with folders). Once moved aside into a
	// conflict copy, their old local descendants no longer exist at relPath:
	// - uploads/mkdirs of moved descendants must be skipped;
	// - record_only/conflict actions for remote descendants must download/mkdir fresh instead
	//   of marking a now-missing local child as synced (which would delete it on the next sync!).
	movedLocalFolders := make(map[string]models.ItemType)
	for _, a := range actions {
		if a.Kind == models.ActionConflictKeepBoth &&
			a.LocalItem != nil && a.LocalItem.ItemType == models.ItemTypeFolder {
			movedLocalFolders[a.RelPath+"/"] = a.ItemType
		}
	}

	movedAncestorRemoteType := func(relPath string) (models.ItemType, bool) {
		for pfx, remType := range movedLocalFolders {
			if strings.HasPrefix(relPath, pfx) {
				return remType, true
			}
		}
		return "", false
	}

	filtered := actions[:0]
	for _, a := range actions {
		if a.Kind == models.ActionDeleteRemote && a.ItemType == models.ItemTypeFolder {
			if _, protected := keepRemoteFolder[a.RelPath]; protected {
				continue
			}
		}
		if a.Kind == models.ActionDeleteLocal && a.ItemType == models.ItemTypeFolder {
			if _, protected := keepLocalFolder[a.RelPath]; protected {
				continue
			}
		}
		if remParentType, moved := movedAncestorRemoteType(a.RelPath); moved {
			switch a.Kind {
			case models.ActionUpload, models.ActionMkdirRemote, models.ActionDeleteLocal:
				continue
			case models.ActionRecordOnly, models.ActionConflictKeepBoth, models.ActionDownload, models.ActionMkdirLocal:
				if remParentType != models.ItemTypeFolder || a.RemoteItem == nil {
					continue
				}
				if a.RemoteItem.ItemType == models.ItemTypeFolder {
					a.Kind = models.ActionMkdirLocal
					a.ItemType = models.ItemTypeFolder
				} else {
					a.Kind = models.ActionDownload
					a.ItemType = models.ItemTypeFile
				}
				a.LocalItem = nil
				a.Reason = "remote descendant of conflicted folder"
			}
		}
		filtered = append(filtered, a)
	}
	return filtered
}
