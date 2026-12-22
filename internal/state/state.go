package state

import (
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"github.com/jpo/omarchy-icloud-sync/internal/config"
	"github.com/jpo/omarchy-icloud-sync/internal/models"
)

// SyncRecord is the baseline metadata for a single synced path.
type SyncRecord struct {
	RelPath         string
	ItemType        models.ItemType
	RemoteID        *string
	RemoteDrivewsID *string
	RemoteETag      *string
	RemoteMtime     *float64
	RemoteSize      *int64
	LocalMtime      *float64
	LocalSize       *int64
	LocalSHA256     *string
	LastSyncedAt    float64
}

// SyncRunInfo summarizes a completed sync run.
type SyncRunInfo struct {
	StartedAt     float64 `json:"started_at"`
	FinishedAt    float64 `json:"finished_at"`
	Status        string  `json:"status"` // "ok" | "auth_required" | "error"
	Uploaded      int     `json:"uploaded"`
	Downloaded    int     `json:"downloaded"`
	DeletedLocal  int     `json:"deleted_local"`
	DeletedRemote int     `json:"deleted_remote"`
	Conflicts     int     `json:"conflicts"`
	Errors        int     `json:"errors"`
	Message       string  `json:"message,omitempty"`
}

// SyncEvent records a single file or folder sync activity event.
type SyncEvent struct {
	ID         int64   `json:"id"`
	OccurredAt float64 `json:"occurred_at"`
	Action     string  `json:"action"` // uploaded | downloaded | deleted_local | deleted_remote | mkdir_local | mkdir_remote | conflict | error
	RelPath    string  `json:"rel_path"`
	Detail     string  `json:"detail,omitempty"`
}

// FolderFingerprint holds server-side folder stats cached for fast incremental skipping.
type FolderFingerprint struct {
	RelPath             string
	DrivewsID           string
	ETag                *string
	DirectChildrenCount *int
	FileCount           *int
	AssetQuota          *int64
	CachedAt            float64
}

const schemaSQL = `
CREATE TABLE IF NOT EXISTS items (
    rel_path TEXT PRIMARY KEY,
    item_type TEXT NOT NULL,
    remote_id TEXT,
    remote_drivewsid TEXT,
    remote_etag TEXT,
    remote_mtime REAL,
    remote_size INTEGER,
    local_mtime REAL,
    local_size INTEGER,
    local_sha256 TEXT,
    last_synced_at REAL NOT NULL
);

CREATE TABLE IF NOT EXISTS runs (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    started_at REAL NOT NULL,
    finished_at REAL NOT NULL,
    status TEXT NOT NULL,
    uploaded INTEGER NOT NULL DEFAULT 0,
    downloaded INTEGER NOT NULL DEFAULT 0,
    deleted_local INTEGER NOT NULL DEFAULT 0,
    deleted_remote INTEGER NOT NULL DEFAULT 0,
    conflicts INTEGER NOT NULL DEFAULT 0,
    errors INTEGER NOT NULL DEFAULT 0,
    message TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS meta (
    key TEXT PRIMARY KEY,
    value TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS folder_cache (
    rel_path TEXT PRIMARY KEY,
    drivewsid TEXT NOT NULL,
    etag TEXT,
    direct_children_count INTEGER,
    file_count INTEGER,
    asset_quota INTEGER,
    cached_at REAL NOT NULL
);

CREATE TABLE IF NOT EXISTS pending_restore (
    rel_path TEXT PRIMARY KEY
);

CREATE TABLE IF NOT EXISTS events (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    occurred_at REAL NOT NULL,
    action TEXT NOT NULL,
    rel_path TEXT NOT NULL,
    detail TEXT NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS idx_events_occurred_at ON events(occurred_at DESC, id DESC);
`

// Store is the SQLite-backed baseline store for 3-way sync state.
// Schema is 100% compatible with the Python version's state.db.
type Store struct {
	DBPath string
	db     *sql.DB
}

func buildSQLiteDSN(dbPath string) string {
	abs, err := filepath.Abs(dbPath)
	if err != nil {
		abs = filepath.Clean(dbPath)
	}
	u := &url.URL{
		Scheme:   "file",
		Path:     filepath.ToSlash(abs),
		RawQuery: "_pragma=busy_timeout(30000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)",
	}
	return u.String()
}

// Open creates or opens a SQLite state database at dbPath with private permissions (0600 db).
func Open(dbPath string) (*Store, error) {
	if err := config.EnsureDirForPrivateFile(filepath.Dir(dbPath), config.GetStateDir()); err != nil {
		return nil, err
	}
	// Pre-create with 0600 if absent so the database is never world-readable.
	if f, err := os.OpenFile(dbPath, os.O_CREATE|os.O_RDWR, 0o600); err == nil {
		_ = f.Close()
	}
	_ = os.Chmod(dbPath, 0o600)

	dsn := buildSQLiteDSN(dbPath)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)

	if _, err := db.Exec(schemaSQL); err != nil {
		_ = db.Close()
		return nil, err
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		_ = os.Chmod(dbPath+suffix, 0o600)
	}
	return &Store{DBPath: dbPath, db: db}, nil
}

// Close closes the underlying SQLite connection.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

func nowFloat() float64 {
	return float64(time.Now().UnixNano()) / 1e9
}

// GetAll returns all tracked baseline items keyed by normalized rel_path.
func (s *Store) GetAll() (map[string]SyncRecord, error) {
	rows, err := s.db.Query(`
		SELECT rel_path, item_type, remote_id, remote_drivewsid, remote_etag,
		       remote_mtime, remote_size, local_mtime, local_size, local_sha256,
		       last_synced_at
		FROM items
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[string]SyncRecord)
	for rows.Next() {
		var (
			rec          SyncRecord
			itemType     string
			remoteID     sql.NullString
			drivewsID    sql.NullString
			etag         sql.NullString
			remoteMtime  sql.NullFloat64
			remoteSize   sql.NullInt64
			localMtime   sql.NullFloat64
			localSize    sql.NullInt64
			localSHA256  sql.NullString
		)
		if err := rows.Scan(
			&rec.RelPath, &itemType, &remoteID, &drivewsID, &etag,
			&remoteMtime, &remoteSize, &localMtime, &localSize, &localSHA256,
			&rec.LastSyncedAt,
		); err != nil {
			return nil, err
		}
		rec.ItemType = models.ItemType(itemType)
		rec.RemoteID = nullStrPtr(remoteID)
		rec.RemoteDrivewsID = nullStrPtr(drivewsID)
		rec.RemoteETag = nullStrPtr(etag)
		rec.RemoteMtime = nullFloatPtr(remoteMtime)
		rec.RemoteSize = nullInt64Ptr(remoteSize)
		rec.LocalMtime = nullFloatPtr(localMtime)
		rec.LocalSize = nullInt64Ptr(localSize)
		rec.LocalSHA256 = nullStrPtr(localSHA256)
		out[rec.RelPath] = rec
	}
	return out, rows.Err()
}

// Upsert inserts or updates a single baseline record and clears any pending_restore marker
// for the path in a single atomic transaction.
func (s *Store) Upsert(rec SyncRecord) error {
	ts := rec.LastSyncedAt
	if ts == 0 {
		ts = nowFloat()
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec(`
		INSERT INTO items (
			rel_path, item_type, remote_id, remote_drivewsid, remote_etag,
			remote_mtime, remote_size, local_mtime, local_size, local_sha256,
			last_synced_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(rel_path) DO UPDATE SET
			item_type=excluded.item_type,
			remote_id=excluded.remote_id,
			remote_drivewsid=excluded.remote_drivewsid,
			remote_etag=excluded.remote_etag,
			remote_mtime=excluded.remote_mtime,
			remote_size=excluded.remote_size,
			local_mtime=excluded.local_mtime,
			local_size=excluded.local_size,
			local_sha256=excluded.local_sha256,
			last_synced_at=excluded.last_synced_at
	`,
		rec.RelPath,
		string(rec.ItemType),
		ptrToNullStr(rec.RemoteID),
		ptrToNullStr(rec.RemoteDrivewsID),
		ptrToNullStr(rec.RemoteETag),
		ptrToNullFloat(rec.RemoteMtime),
		ptrToNullInt64(rec.RemoteSize),
		ptrToNullFloat(rec.LocalMtime),
		ptrToNullInt64(rec.LocalSize),
		ptrToNullStr(rec.LocalSHA256),
		ts,
	); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM pending_restore WHERE rel_path = ?", rec.RelPath); err != nil {
		return err
	}
	return tx.Commit()
}

// Delete removes a path from the baseline and clears any pending_restore marker
// in a single atomic transaction.
func (s *Store) Delete(relPath string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec("DELETE FROM items WHERE rel_path = ?", relPath); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM pending_restore WHERE rel_path = ?", relPath); err != nil {
		return err
	}
	return tx.Commit()
}

// SyncBatch groups baseline item upserts and deletes into one atomic SQLite transaction.
type SyncBatch struct {
	Upserts     []SyncRecord
	DeletePaths []string
}

// IsEmpty reports whether the batch contains no mutations.
func (b SyncBatch) IsEmpty() bool {
	return len(b.Upserts) == 0 && len(b.DeletePaths) == 0
}

// CommitSyncBatch atomically persists a batch of baseline upserts and deletes
// (clearing matching pending_restore markers) in a single SQLite transaction.
func (s *Store) CommitSyncBatch(batch SyncBatch) error {
	if batch.IsEmpty() {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	now := nowFloat()

	if len(batch.Upserts) > 0 {
		upsertStmt, err := tx.Prepare(`
			INSERT INTO items (
				rel_path, item_type, remote_id, remote_drivewsid, remote_etag,
				remote_mtime, remote_size, local_mtime, local_size, local_sha256,
				last_synced_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(rel_path) DO UPDATE SET
				item_type=excluded.item_type,
				remote_id=excluded.remote_id,
				remote_drivewsid=excluded.remote_drivewsid,
				remote_etag=excluded.remote_etag,
				remote_mtime=excluded.remote_mtime,
				remote_size=excluded.remote_size,
				local_mtime=excluded.local_mtime,
				local_size=excluded.local_size,
				local_sha256=excluded.local_sha256,
				last_synced_at=excluded.last_synced_at
		`)
		if err != nil {
			return err
		}
		clearStmt, err := tx.Prepare("DELETE FROM pending_restore WHERE rel_path = ?")
		if err != nil {
			_ = upsertStmt.Close()
			return err
		}
		for _, rec := range batch.Upserts {
			ts := rec.LastSyncedAt
			if ts == 0 {
				ts = now
			}
			if _, err := upsertStmt.Exec(
				rec.RelPath,
				string(rec.ItemType),
				ptrToNullStr(rec.RemoteID),
				ptrToNullStr(rec.RemoteDrivewsID),
				ptrToNullStr(rec.RemoteETag),
				ptrToNullFloat(rec.RemoteMtime),
				ptrToNullInt64(rec.RemoteSize),
				ptrToNullFloat(rec.LocalMtime),
				ptrToNullInt64(rec.LocalSize),
				ptrToNullStr(rec.LocalSHA256),
				ts,
			); err != nil {
				_ = clearStmt.Close()
				_ = upsertStmt.Close()
				return err
			}
			if _, err := clearStmt.Exec(rec.RelPath); err != nil {
				_ = clearStmt.Close()
				_ = upsertStmt.Close()
				return err
			}
		}
		if err := clearStmt.Close(); err != nil {
			_ = upsertStmt.Close()
			return err
		}
		if err := upsertStmt.Close(); err != nil {
			return err
		}
	}

	if len(batch.DeletePaths) > 0 {
		delStmt, err := tx.Prepare("DELETE FROM items WHERE rel_path = ?")
		if err != nil {
			return err
		}
		clearStmt, err := tx.Prepare("DELETE FROM pending_restore WHERE rel_path = ?")
		if err != nil {
			_ = delStmt.Close()
			return err
		}
		for _, relPath := range batch.DeletePaths {
			if _, err := delStmt.Exec(relPath); err != nil {
				_ = clearStmt.Close()
				_ = delStmt.Close()
				return err
			}
			if _, err := clearStmt.Exec(relPath); err != nil {
				_ = clearStmt.Close()
				_ = delStmt.Close()
				return err
			}
		}
		if err := clearStmt.Close(); err != nil {
			_ = delStmt.Close()
			return err
		}
		if err := delStmt.Close(); err != nil {
			return err
		}
	}

	return tx.Commit()
}

// CountItems returns (fileCount, folderCount) currently tracked.
func (s *Store) CountItems() (int, int, error) {
	var files, folders int
	err := s.db.QueryRow(`
		SELECT
			COALESCE(SUM(CASE WHEN item_type = 'file' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN item_type = 'folder' THEN 1 ELSE 0 END), 0)
		FROM items
	`).Scan(&files, &folders)
	return files, folders, err
}

// RecordRun persists a sync run summary and retains the latest 100 runs.
func (s *Store) RecordRun(run SyncRunInfo) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	_, err = tx.Exec(`
		INSERT INTO runs (
			started_at, finished_at, status, uploaded, downloaded,
			deleted_local, deleted_remote, conflicts, errors, message
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		run.StartedAt, run.FinishedAt, run.Status,
		run.Uploaded, run.Downloaded, run.DeletedLocal, run.DeletedRemote,
		run.Conflicts, run.Errors, run.Message,
	)
	if err != nil {
		return err
	}
	_, err = tx.Exec("DELETE FROM runs WHERE id NOT IN (SELECT id FROM runs ORDER BY id DESC LIMIT 100)")
	if err != nil {
		return err
	}
	return tx.Commit()
}

// GetLastRun returns the most recent recorded sync run, or nil.
func (s *Store) GetLastRun() (*SyncRunInfo, error) {
	var run SyncRunInfo
	err := s.db.QueryRow(`
		SELECT started_at, finished_at, status, uploaded, downloaded,
		       deleted_local, deleted_remote, conflicts, errors, message
		FROM runs ORDER BY id DESC LIMIT 1
	`).Scan(
		&run.StartedAt, &run.FinishedAt, &run.Status,
		&run.Uploaded, &run.Downloaded, &run.DeletedLocal, &run.DeletedRemote,
		&run.Conflicts, &run.Errors, &run.Message,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &run, nil
}

// ListRecentRuns returns up to limit most recent sync runs, newest first.
func (s *Store) ListRecentRuns(limit int) ([]SyncRunInfo, error) {
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	rows, err := s.db.Query(`
		SELECT started_at, finished_at, status, uploaded, downloaded,
		       deleted_local, deleted_remote, conflicts, errors, message
		FROM runs ORDER BY id DESC LIMIT ?
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var runs []SyncRunInfo
	for rows.Next() {
		var run SyncRunInfo
		if err := rows.Scan(
			&run.StartedAt, &run.FinishedAt, &run.Status,
			&run.Uploaded, &run.Downloaded, &run.DeletedLocal, &run.DeletedRemote,
			&run.Conflicts, &run.Errors, &run.Message,
		); err != nil {
			return nil, err
		}
		runs = append(runs, run)
	}
	return runs, rows.Err()
}

// RecordEvents persists per-file sync activity events and retains the latest 500 events.
func (s *Store) RecordEvents(events []SyncEvent) error {
	if len(events) == 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.Prepare(`
		INSERT INTO events (occurred_at, action, rel_path, detail)
		VALUES (?, ?, ?, ?)
	`)
	if err != nil {
		return err
	}
	defer stmt.Close()

	now := nowFloat()
	for _, ev := range events {
		ts := ev.OccurredAt
		if ts == 0 {
			ts = now
		}
		if _, err := stmt.Exec(ts, ev.Action, ev.RelPath, ev.Detail); err != nil {
			return err
		}
	}
	if _, err := tx.Exec("DELETE FROM events WHERE id NOT IN (SELECT id FROM events ORDER BY id DESC LIMIT 500)"); err != nil {
		return err
	}
	return tx.Commit()
}

// ListRecentEvents returns up to limit most recent sync activity events, newest first.
func (s *Store) ListRecentEvents(limit int) ([]SyncEvent, error) {
	if limit <= 0 {
		limit = 25
	}
	if limit > 500 {
		limit = 500
	}
	rows, err := s.db.Query(`
		SELECT id, occurred_at, action, rel_path, detail
		FROM events
		ORDER BY occurred_at DESC, id DESC
		LIMIT ?
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []SyncEvent
	for rows.Next() {
		var ev SyncEvent
		if err := rows.Scan(&ev.ID, &ev.OccurredAt, &ev.Action, &ev.RelPath, &ev.Detail); err != nil {
			return nil, err
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}

// ListRecentFiles returns up to limit tracked files ordered by most recently synced/modified.
func (s *Store) ListRecentFiles(limit int) ([]SyncRecord, error) {
	if limit <= 0 {
		limit = 25
	}
	if limit > 500 {
		limit = 500
	}
	rows, err := s.db.Query(`
		SELECT rel_path, item_type, remote_id, remote_drivewsid, remote_etag,
		       remote_mtime, remote_size, local_mtime, local_size, local_sha256, last_synced_at
		FROM items
		WHERE item_type = 'file'
		ORDER BY last_synced_at DESC, COALESCE(local_mtime, remote_mtime, 0) DESC, rel_path ASC
		LIMIT ?
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []SyncRecord
	for rows.Next() {
		var (
			rec            SyncRecord
			itemType       string
			remoteID       sql.NullString
			remoteDriveID  sql.NullString
			remoteETag     sql.NullString
			remoteMtime    sql.NullFloat64
			remoteSize     sql.NullInt64
			localMtime     sql.NullFloat64
			localSize      sql.NullInt64
			localSHA256    sql.NullString
		)
		if err := rows.Scan(
			&rec.RelPath, &itemType, &remoteID, &remoteDriveID, &remoteETag,
			&remoteMtime, &remoteSize, &localMtime, &localSize, &localSHA256, &rec.LastSyncedAt,
		); err != nil {
			return nil, err
		}
		rec.ItemType = models.ItemType(itemType)
		rec.RemoteID = nullStrPtr(remoteID)
		rec.RemoteDrivewsID = nullStrPtr(remoteDriveID)
		rec.RemoteETag = nullStrPtr(remoteETag)
		rec.RemoteMtime = nullFloatPtr(remoteMtime)
		rec.RemoteSize = nullInt64Ptr(remoteSize)
		rec.LocalMtime = nullFloatPtr(localMtime)
		rec.LocalSize = nullInt64Ptr(localSize)
		rec.LocalSHA256 = nullStrPtr(localSHA256)
		out = append(out, rec)
	}
	return out, rows.Err()
}

// SetMeta persists a key-value metadata entry.
func (s *Store) SetMeta(key, value string) error {
	_, err := s.db.Exec(`
		INSERT INTO meta (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value
	`, key, value)
	return err
}

// GetMeta reads a metadata entry by key, returning ("", false, nil) if absent.
func (s *Store) GetMeta(key string) (string, bool, error) {
	var val string
	err := s.db.QueryRow("SELECT value FROM meta WHERE key = ?", key).Scan(&val)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return val, true, nil
}

// DeleteMeta removes a metadata entry if present.
func (s *Store) DeleteMeta(key string) error {
	_, err := s.db.Exec("DELETE FROM meta WHERE key = ?", key)
	return err
}

// RecordAuthTime stores the timestamp of the most recent interactive auth / 2FA refresh.
func (s *Store) RecordAuthTime(ts ...float64) (float64, error) {
	val := nowFloat()
	if len(ts) > 0 && ts[0] > 0 {
		val = ts[0]
	}
	return val, s.SetMeta("last_auth_at", fmt.Sprintf("%.3f", val))
}

// GetLastAuthTime returns the Unix timestamp of the last recorded auth refresh, or nil.
func (s *Store) GetLastAuthTime() (*float64, error) {
	return s.getMetaFloat("last_auth_at")
}

// RecordFullScanTime stores the timestamp of the most recent full remote scan.
func (s *Store) RecordFullScanTime(ts ...float64) (float64, error) {
	val := nowFloat()
	if len(ts) > 0 && ts[0] > 0 {
		val = ts[0]
	}
	return val, s.SetMeta("last_full_scan_at", fmt.Sprintf("%.3f", val))
}

// GetLastFullScanTime returns the Unix timestamp of the last full remote scan, or nil.
func (s *Store) GetLastFullScanTime() (*float64, error) {
	return s.getMetaFloat("last_full_scan_at")
}

func (s *Store) getMetaFloat(key string) (*float64, error) {
	raw, ok, err := s.GetMeta(key)
	if err != nil || !ok {
		return nil, err
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return nil, nil
	}
	return &v, nil
}

// GetFolderCache returns all cached folder fingerprints keyed by rel_path.
func (s *Store) GetFolderCache() (map[string]FolderFingerprint, error) {
	rows, err := s.db.Query(`
		SELECT rel_path, drivewsid, etag, direct_children_count,
		       file_count, asset_quota, cached_at
		FROM folder_cache
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[string]FolderFingerprint)
	for rows.Next() {
		var (
			fp       FolderFingerprint
			etag     sql.NullString
			direct   sql.NullInt64
			files    sql.NullInt64
			quota    sql.NullInt64
		)
		if err := rows.Scan(
			&fp.RelPath, &fp.DrivewsID, &etag, &direct, &files, &quota, &fp.CachedAt,
		); err != nil {
			return nil, err
		}
		fp.ETag = nullStrPtr(etag)
		fp.DirectChildrenCount = nullIntPtr(direct)
		fp.FileCount = nullIntPtr(files)
		fp.AssetQuota = nullInt64Ptr(quota)
		out[fp.RelPath] = fp
	}
	return out, rows.Err()
}

// SaveFolderCache upserts folder fingerprints in a single transaction.
func (s *Store) SaveFolderCache(fps []FolderFingerprint) error {
	if len(fps) == 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.Prepare(`
		INSERT INTO folder_cache (
			rel_path, drivewsid, etag, direct_children_count,
			file_count, asset_quota, cached_at
		) VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(rel_path) DO UPDATE SET
			drivewsid=excluded.drivewsid,
			etag=excluded.etag,
			direct_children_count=excluded.direct_children_count,
			file_count=excluded.file_count,
			asset_quota=excluded.asset_quota,
			cached_at=excluded.cached_at
	`)
	if err != nil {
		return err
	}
	defer stmt.Close()

	now := nowFloat()
	for _, fp := range fps {
		ts := fp.CachedAt
		if ts == 0 {
			ts = now
		}
		if _, err := stmt.Exec(
			fp.RelPath,
			fp.DrivewsID,
			ptrToNullStr(fp.ETag),
			ptrToNullInt(fp.DirectChildrenCount),
			ptrToNullInt(fp.FileCount),
			ptrToNullInt64(fp.AssetQuota),
			ts,
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ClearFolderCache removes all cached folder fingerprints from folder_cache.
func (s *Store) ClearFolderCache() error {
	_, err := s.db.Exec("DELETE FROM folder_cache")
	return err
}

func expandAncestorPaths(relPaths map[string]struct{}) map[string]struct{} {
	expanded := make(map[string]struct{})
	for rel := range relPaths {
		trimmed := strings.Trim(rel, "/")
		if trimmed == "" {
			continue
		}
		parts := strings.Split(trimmed, "/")
		for i := 1; i <= len(parts); i++ {
			expanded[strings.Join(parts[:i], "/")] = struct{}{}
		}
	}
	return expanded
}

// UpdateFolderCache atomically saves non-dirty folder fingerprints and deletes all dirty
// paths (and their ancestor folders) from folder_cache in a single SQLite transaction.
func (s *Store) UpdateFolderCache(fps []FolderFingerprint, invalidate map[string]struct{}) error {
	return s.CommitFolderCacheState(fps, invalidate, nil, "", false)
}

// CommitFolderCacheState atomically saves non-dirty folder fingerprints, deletes dirty paths
// (and their ancestor folders), optionally prunes folders absent from validFolders, and
// optionally persists filter_signature and last_full_scan_at in one SQLite transaction.
func (s *Store) CommitFolderCacheState(
	fps []FolderFingerprint,
	invalidate map[string]struct{},
	validFolders map[string]struct{},
	filterSig string,
	recordFullScan bool,
) error {
	dirty := expandAncestorPaths(invalidate)
	var clean []FolderFingerprint
	for _, fp := range fps {
		if _, isDirty := dirty[strings.Trim(fp.RelPath, "/")]; !isDirty {
			clean = append(clean, fp)
		}
	}
	if len(clean) == 0 && len(dirty) == 0 && validFolders == nil && filterSig == "" && !recordFullScan {
		return nil
	}

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if len(clean) > 0 {
		stmt, err := tx.Prepare(`
			INSERT INTO folder_cache (
				rel_path, drivewsid, etag, direct_children_count,
				file_count, asset_quota, cached_at
			) VALUES (?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(rel_path) DO UPDATE SET
				drivewsid=excluded.drivewsid,
				etag=excluded.etag,
				direct_children_count=excluded.direct_children_count,
				file_count=excluded.file_count,
				asset_quota=excluded.asset_quota,
				cached_at=excluded.cached_at
		`)
		if err != nil {
			return err
		}
		now := nowFloat()
		for _, fp := range clean {
			ts := fp.CachedAt
			if ts == 0 {
				ts = now
			}
			if _, err := stmt.Exec(
				fp.RelPath,
				fp.DrivewsID,
				ptrToNullStr(fp.ETag),
				ptrToNullInt(fp.DirectChildrenCount),
				ptrToNullInt(fp.FileCount),
				ptrToNullInt64(fp.AssetQuota),
				ts,
			); err != nil {
				_ = stmt.Close()
				return err
			}
		}
		if err := stmt.Close(); err != nil {
			return err
		}
	}

	if len(dirty) > 0 {
		delStmt, err := tx.Prepare("DELETE FROM folder_cache WHERE rel_path = ?")
		if err != nil {
			return err
		}
		for p := range dirty {
			if _, err := delStmt.Exec(p); err != nil {
				_ = delStmt.Close()
				return err
			}
		}
		if err := delStmt.Close(); err != nil {
			return err
		}
	}

	if validFolders != nil {
		rows, err := tx.Query("SELECT rel_path FROM folder_cache")
		if err != nil {
			return err
		}
		var stale []string
		for rows.Next() {
			var p string
			if err := rows.Scan(&p); err != nil {
				_ = rows.Close()
				return err
			}
			if _, ok := validFolders[p]; !ok {
				stale = append(stale, p)
			}
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if len(stale) > 0 {
			pruneStmt, err := tx.Prepare("DELETE FROM folder_cache WHERE rel_path = ?")
			if err != nil {
				return err
			}
			for _, p := range stale {
				if _, err := pruneStmt.Exec(p); err != nil {
					_ = pruneStmt.Close()
					return err
				}
			}
			if err := pruneStmt.Close(); err != nil {
				return err
			}
		}
	}

	if filterSig != "" {
		if _, err := tx.Exec(`
			INSERT INTO meta (key, value) VALUES ('filter_signature', ?)
			ON CONFLICT(key) DO UPDATE SET value=excluded.value
		`, filterSig); err != nil {
			return err
		}
	}

	if recordFullScan {
		nowStr := strconv.FormatFloat(nowFloat(), 'f', 6, 64)
		if _, err := tx.Exec(`
			INSERT INTO meta (key, value) VALUES ('last_full_scan_at', ?)
			ON CONFLICT(key) DO UPDATE SET value=excluded.value
		`, nowStr); err != nil {
			return err
		}
	}

	return tx.Commit()
}

// InvalidateFolderCache removes specific folders and all their ancestor folders from folder_cache.
func (s *Store) InvalidateFolderCache(relPaths map[string]struct{}) error {
	if len(relPaths) == 0 {
		return nil
	}
	toDelete := expandAncestorPaths(relPaths)
	if len(toDelete) == 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.Prepare("DELETE FROM folder_cache WHERE rel_path = ?")
	if err != nil {
		return err
	}
	defer stmt.Close()

	for p := range toDelete {
		if _, err := stmt.Exec(p); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// PruneFolderCache removes cached folder entries that no longer exist.
func (s *Store) PruneFolderCache(validFolderPaths map[string]struct{}) error {
	rows, err := s.db.Query("SELECT rel_path FROM folder_cache")
	if err != nil {
		return err
	}
	var stale []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			_ = rows.Close()
			return err
		}
		if _, ok := validFolderPaths[p]; !ok {
			stale = append(stale, p)
		}
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if len(stale) == 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.Prepare("DELETE FROM folder_cache WHERE rel_path = ?")
	if err != nil {
		return err
	}
	defer stmt.Close()

	for _, p := range stale {
		if _, err := stmt.Exec(p); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// AddPendingRestores durably records tracked paths whose remote copies must be restored locally
// (e.g. descendants of a keep-both conflicted folder) so a failed download on retry is never
// misinterpreted as a local user deletion.
func (s *Store) AddPendingRestores(relPaths []string) error {
	if len(relPaths) == 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.Prepare("INSERT OR IGNORE INTO pending_restore (rel_path) VALUES (?)")
	if err != nil {
		return err
	}
	defer stmt.Close()

	for _, p := range relPaths {
		if p == "" {
			continue
		}
		if _, err := stmt.Exec(p); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// GetPendingRestores returns all paths awaiting restoration from remote.
func (s *Store) GetPendingRestores() (map[string]struct{}, error) {
	rows, err := s.db.Query("SELECT rel_path FROM pending_restore")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]struct{})
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		out[p] = struct{}{}
	}
	return out, rows.Err()
}

// ClearPendingRestore removes a path from pending_restore once its restore or reconciliation completes.
func (s *Store) ClearPendingRestore(relPath string) error {
	_, err := s.db.Exec("DELETE FROM pending_restore WHERE rel_path = ?", relPath)
	return err
}

func nullStrPtr(v sql.NullString) *string {
	if !v.Valid {
		return nil
	}
	s := v.String
	return &s
}

func nullFloatPtr(v sql.NullFloat64) *float64 {
	if !v.Valid {
		return nil
	}
	f := v.Float64
	return &f
}

func nullInt64Ptr(v sql.NullInt64) *int64 {
	if !v.Valid {
		return nil
	}
	n := v.Int64
	return &n
}

func nullIntPtr(v sql.NullInt64) *int {
	if !v.Valid {
		return nil
	}
	n := int(v.Int64)
	return &n
}

func ptrToNullStr(p *string) sql.NullString {
	if p == nil {
		return sql.NullString{}
	}
	return sql.NullString{String: *p, Valid: true}
}

func ptrToNullFloat(p *float64) sql.NullFloat64 {
	if p == nil {
		return sql.NullFloat64{}
	}
	return sql.NullFloat64{Float64: *p, Valid: true}
}

func ptrToNullInt64(p *int64) sql.NullInt64 {
	if p == nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: *p, Valid: true}
}

func ptrToNullInt(p *int) sql.NullInt64 {
	if p == nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: int64(*p), Valid: true}
}
