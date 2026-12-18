package icloud

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"

	"github.com/jpo/omarchy-icloud-sync/internal/config"
	"github.com/jpo/omarchy-icloud-sync/internal/engine"
	"github.com/jpo/omarchy-icloud-sync/internal/ignore"
	"github.com/jpo/omarchy-icloud-sync/internal/models"
	"github.com/jpo/omarchy-icloud-sync/internal/state"
)

const (
	cloudDocsZone          = "com.apple.CloudDocs"
	cloudDocsRootDriveID   = "FOLDER::com.apple.CloudDocs::root"
	defaultBatchTimeout    = 25 * time.Second
	defaultRequestTimeout  = 60 * time.Second
	defaultBatchMaxChild   = 300
	maxFolderResponseBytes = 32 << 20 // 32 MiB cap for batched folder listings
	maxMetaResponseBytes   = 4 << 20  // 4 MiB cap for metadata/mutation JSON responses
)

// isSafePathSegment validates a single remote filename or folder name from Apple APIs.
func isSafePathSegment(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	if strings.ContainsAny(name, "/\\\x00") {
		return false
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

func (a *DriveAdapter) validateTransferURL(rawURL string) error {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Hostname() == "" {
		return fmt.Errorf("invalid iCloud transfer URL")
	}
	if a.Client.Session().allowTestEndpoints {
		if !strings.EqualFold(u.Scheme, "https") && !strings.EqualFold(u.Scheme, "http") {
			return fmt.Errorf("invalid iCloud transfer URL scheme %q", u.Scheme)
		}
		return nil
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return fmt.Errorf("refusing non-HTTPS iCloud transfer URL")
	}
	if !isTrustedAppleTransferHost(u.Hostname()) {
		return fmt.Errorf("refusing iCloud transfer URL with untrusted host %q", u.Hostname())
	}
	return nil
}

var cookieTokenRe = regexp.MustCompile(`\bt=([^:]+)`)

// DriveNode represents a raw iCloud Drive item returned by drivews.
type DriveNode struct {
	Data map[string]any
}

func (n *DriveNode) HasRawName() bool {
	name, _ := n.Data["name"].(string)
	return name != ""
}

func (n *DriveNode) Name() string {
	name, _ := n.Data["name"].(string)
	if name == "" {
		name, _ = n.Data["drivewsid"].(string)
		if name == cloudDocsRootDriveID {
			name = "root"
		}
		if name == "" {
			name = "<UNKNOWN>"
		}
	}
	if ext, ok := n.Data["extension"].(string); ok && ext != "" {
		return name + "." + ext
	}
	return name
}

func (n *DriveNode) Type() string {
	t, _ := n.Data["type"].(string)
	if t == "" {
		if id, _ := n.Data["drivewsid"].(string); id == "TRASH_ROOT" {
			return "trash"
		}
		return "unknown"
	}
	return strings.ToLower(t)
}

func (n *DriveNode) DrivewsID() string {
	s, _ := n.Data["drivewsid"].(string)
	return s
}

func (n *DriveNode) DocwsID() string {
	s, _ := n.Data["docwsid"].(string)
	return s
}

func (n *DriveNode) Zone() string {
	if z, ok := n.Data["zone"].(string); ok && z != "" {
		return z
	}
	return cloudDocsZone
}

func (n *DriveNode) ETag() *string {
	if s, ok := n.Data["etag"].(string); ok && s != "" {
		return &s
	}
	return nil
}

func (n *DriveNode) OwnerRecordName() string {
	prefix := strings.SplitN(n.DrivewsID(), "::", 2)[0]
	if prefix != "FILE_IN_SHARED_FOLDER" && prefix != "FOLDER_IN_SHARED_FOLDER" {
		return ""
	}
	if n.Data["share"] == nil && n.Data["shareID"] == nil {
		return ""
	}
	owner, ok := n.Data["owner"].(map[string]any)
	if !ok {
		return ""
	}
	name, _ := owner["ownerRecordName"].(string)
	return name
}

func optInt(val any) *int {
	switch v := val.(type) {
	case float64:
		i := int(v)
		return &i
	case int:
		i := v
		return &i
	case int64:
		i := int(v)
		return &i
	case json.Number:
		if i, err := v.Int64(); err == nil {
			iv := int(i)
			return &iv
		}
	case string:
		if i, err := strconv.Atoi(v); err == nil {
			return &i
		}
	}
	return nil
}

func optInt64(val any) *int64 {
	switch v := val.(type) {
	case float64:
		i := int64(v)
		return &i
	case int:
		i := int64(v)
		return &i
	case int64:
		i := v
		return &i
	case json.Number:
		if i, err := v.Int64(); err == nil {
			return &i
		}
	case string:
		if i, err := strconv.ParseInt(v, 10, 64); err == nil {
			return &i
		}
	}
	return nil
}

func parseAppleDate(raw any) float64 {
	s, ok := raw.(string)
	if !ok || s == "" {
		return 0
	}
	for _, layout := range []string{
		time.RFC3339,
		time.RFC3339Nano,
		"2006-01-02T15:04:05Z",
		"2006-01-02T15:04:05-07:00",
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return float64(t.UTC().UnixNano()) / 1e9
		}
	}
	return 0
}

func nodeToRemoteItem(relPath string, node *DriveNode) models.RemoteItem {
	nt := node.Type()
	isFolder := nt == "folder" || nt == "app_library"
	var size int64
	if !isFolder {
		if sz := optInt64(node.Data["size"]); sz != nil {
			size = *sz
		}
	}
	mtime := parseAppleDate(node.Data["dateModified"])
	if mtime == 0 {
		mtime = parseAppleDate(node.Data["dateChanged"])
	}
	remoteID := node.DocwsID()
	if remoteID == "" {
		remoteID = node.DrivewsID()
	}
	itemType := models.ItemTypeFile
	if isFolder {
		itemType = models.ItemTypeFolder
	}
	item := models.RemoteItem{
		RelPath:      relPath,
		ItemType:     itemType,
		RemoteID:     remoteID,
		DrivewsID:    node.DrivewsID(),
		ETag:         node.ETag(),
		Size:         size,
		Mtime:        mtime,
		Zone:         node.Zone(),
		IsAppLibrary: nt == "app_library",
	}
	if isFolder {
		item.DirectChildrenCount = optInt(node.Data["directChildrenCount"])
		item.FileCount = optInt(node.Data["fileCount"])
		item.AssetQuota = optInt64(node.Data["assetQuota"])
	}
	return item
}

// DriveAdapter implements engine.RemoteDriveBackend and engine.StreamingDriveBackend over Apple's Drive REST APIs.
type DriveAdapter struct {
	Client           *Client
	driveRoot        string
	documentRoot     string
	ScanWorkers      int
	ScanBatchSize    int
	BatchMaxChildren int

	cacheMu          sync.RWMutex
	nodeCache        map[string]*DriveNode
	rootNode         *DriveNode

	uploadLocksMu sync.Mutex
	uploadLocks   map[string]*sync.Mutex

	statsMu                sync.Mutex
	LastScanSkippedFolders int
	LastScanEmptyFolders   int
}

// NewDriveAdapter creates a DriveAdapter from an authenticated Client.
func NewDriveAdapter(ctx context.Context, client *Client, scanWorkers, scanBatchSize int) (*DriveAdapter, error) {
	if client.Requires2FA() || client.Requires2SA() {
		return nil, &models.AuthRequiredError{Msg: "iCloud session requires Two-Factor Authentication. Run 'icloud-sync reauth'."}
	}
	if err := client.EnsureDrivePCS(ctx); err != nil {
		return nil, err
	}
	driveURL, err := client.GetWebserviceURL("drivews")
	if err != nil {
		return nil, err
	}
	docURL, err := client.GetWebserviceURL("docws")
	if err != nil {
		return nil, err
	}
	if scanWorkers < 1 {
		scanWorkers = 4
	}
	if scanBatchSize < 1 {
		scanBatchSize = 12
	}
	return &DriveAdapter{
		Client:           client,
		driveRoot:        driveURL,
		documentRoot:     docURL,
		ScanWorkers:      scanWorkers,
		ScanBatchSize:    scanBatchSize,
		BatchMaxChildren: defaultBatchMaxChild,
		nodeCache:        make(map[string]*DriveNode),
		uploadLocks:      make(map[string]*sync.Mutex),
	}, nil
}

// Connect establishes a non-interactive DriveAdapter using only the cached trusted session.
func Connect(ctx context.Context, cfg config.SyncConfig, sessionDir string) (*DriveAdapter, error) {
	if cfg.AppleID == "" {
		return nil, &models.AuthRequiredError{Msg: "apple_id is not configured. Run 'icloud-sync init' first."}
	}
	client, err := NewClient(cfg.AppleID, sessionDir, cfg.ChinaMainland)
	if err != nil {
		return nil, err
	}
	if err := client.AuthenticateCached(ctx); err != nil {
		return nil, err
	}
	return NewDriveAdapter(ctx, client, cfg.ScanWorkers, cfg.ScanBatchSize)
}

func isAuthAPIError(err error) bool {
	if errors.Is(err, models.ErrAuthRequired) {
		return true
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		if apiErr.StatusCode == 401 || apiErr.StatusCode == 421 || apiErr.StatusCode == 450 {
			return true
		}
		lower := strings.ToLower(apiErr.Reason)
		if strings.Contains(lower, "authentication") || strings.Contains(lower, "missing apple_id") || strings.Contains(lower, "token") {
			return true
		}
	}
	return false
}

func isRetryableError(err error) bool {
	if errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		switch apiErr.StatusCode {
		case 429, 500, 502, 503, 504:
			return true
		}
	}
	return false
}

func withRetry[T any](ctx context.Context, maxAttempts int, baseDelay time.Duration, fn func() (T, error)) (T, error) {
	var zero T
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	for attempt := 1; ; attempt++ {
		val, err := fn()
		if err == nil {
			return val, nil
		}
		if isAuthAPIError(err) {
			return zero, &models.AuthRequiredError{
				Msg: "iCloud authentication or 2FA re-verification required",
				Err: err,
			}
		}
		if !isRetryableError(err) || attempt >= maxAttempts {
			var apiErr *APIError
			if errors.As(err, &apiErr) && apiErr.StatusCode == 429 {
				return zero, &models.RateLimitError{Msg: "iCloud rate-limited request", Err: err}
			}
			return zero, err
		}
		delay := time.Duration(float64(baseDelay) * math.Pow(2, float64(attempt-1)))
		slog.Warn("transient iCloud API error; retrying", "err", err, "delay", delay, "attempt", attempt, "max", maxAttempts)
		select {
		case <-ctx.Done():
			return zero, ctx.Err()
		case <-time.After(delay):
		}
	}
}

func (a *DriveAdapter) getCachedNode(relPath string) *DriveNode {
	a.cacheMu.RLock()
	defer a.cacheMu.RUnlock()
	return a.nodeCache[relPath]
}

func (a *DriveAdapter) setCachedNode(relPath string, node *DriveNode) {
	a.cacheMu.Lock()
	defer a.cacheMu.Unlock()
	a.nodeCache[relPath] = node
}

func (a *DriveAdapter) clearNodeCache() {
	a.cacheMu.Lock()
	defer a.cacheMu.Unlock()
	a.nodeCache = make(map[string]*DriveNode)
}

func (a *DriveAdapter) getParentLock(parentRel string) *sync.Mutex {
	a.uploadLocksMu.Lock()
	defer a.uploadLocksMu.Unlock()
	mu, ok := a.uploadLocks[parentRel]
	if !ok {
		mu = &sync.Mutex{}
		a.uploadLocks[parentRel] = mu
	}
	return mu
}

func (a *DriveAdapter) getTokenFromCookie() (string, error) {
	val := a.Client.Session().GetCookie("X-APPLE-WEBAUTH-VALIDATE")
	if val == "" {
		return "", &models.AuthRequiredError{Msg: "X-APPLE-WEBAUTH-VALIDATE token cookie not found"}
	}
	m := cookieTokenRe.FindStringSubmatch(val)
	if len(m) < 2 {
		return "", &models.AuthRequiredError{Msg: "cannot extract token from X-APPLE-WEBAUTH-VALIDATE cookie"}
	}
	return m[1], nil
}

func (a *DriveAdapter) retrieveFolders(ctx context.Context, payload []map[string]any, timeout time.Duration) ([]map[string]any, error) {
	resp, err := a.Client.Session().Do(ctx, http.MethodPost, a.driveRoot+"/retrieveItemDetailsInFolders", RequestOptions{
		Params:         a.Client.ParamsCopy(),
		JSONBody:       payload,
		AllowRedirects: false,
		Timeout:        timeout,
	})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := readBoundedBody(resp.Body, maxFolderResponseBytes)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return nil, &APIError{StatusCode: resp.StatusCode, Reason: "Drive redirect not followed", Body: body}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &APIError{StatusCode: resp.StatusCode, Reason: parseErrorReason(body, resp.Status), Body: body}
	}
	var out []map[string]any
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("unexpected response from retrieveItemDetailsInFolders: %w", err)
	}
	return out, nil
}

func validateFolderEntryStatus(entry map[string]any, expectedID string) error {
	if expectedID != "" {
		id, _ := entry["drivewsid"].(string)
		if id != expectedID {
			return fmt.Errorf("remote folder response drivewsid mismatch: got %q, want %q", id, expectedID)
		}
	}
	if st, _ := entry["status"].(string); st != "" && !strings.EqualFold(st, "OK") {
		if strings.EqualFold(st, "RETRY") {
			// Return HTTP 503-equivalent retryable APIError so withRetry retries transient Apple RETRY statuses.
			return &APIError{StatusCode: http.StatusServiceUnavailable, Code: st, Reason: "iCloud folder status RETRY"}
		}
		if strings.EqualFold(st, "NOT_FOUND") {
			return os.ErrNotExist
		}
		return &APIError{StatusCode: http.StatusOK, Code: st, Reason: fmt.Sprintf("iCloud folder status %s", st)}
	}
	return nil
}

func (a *DriveAdapter) getNodeData(ctx context.Context, drivewsID string, shareID any) (map[string]any, error) {
	entry := map[string]any{
		"drivewsid":   drivewsID,
		"partialData": false,
	}
	if shareID != nil {
		entry["shareID"] = shareID
	}
	return withRetry(ctx, 4, 2*time.Second, func() (map[string]any, error) {
		items, err := a.retrieveFolders(ctx, []map[string]any{entry}, defaultRequestTimeout)
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			if id, _ := item["drivewsid"].(string); id == drivewsID {
				if err := validateFolderEntryStatus(item, drivewsID); err != nil {
					return nil, err
				}
				return item, nil
			}
		}
		return nil, fmt.Errorf("missing matching drivewsid %s in retrieveItemDetailsInFolders response", drivewsID)
	})
}

func (a *DriveAdapter) getRoot(ctx context.Context, refresh bool) (*DriveNode, error) {
	a.cacheMu.RLock()
	cached := a.rootNode
	a.cacheMu.RUnlock()
	if !refresh && cached != nil {
		return cached, nil
	}
	data, err := a.getNodeData(ctx, cloudDocsRootDriveID, nil)
	if err != nil {
		return nil, err
	}
	node := &DriveNode{Data: data}
	a.cacheMu.Lock()
	a.rootNode = node
	a.cacheMu.Unlock()
	return node, nil
}

func (a *DriveAdapter) getNodeChildren(ctx context.Context, node *DriveNode, force bool) ([]*DriveNode, error) {
	rawItems, hasItems := node.Data["items"].([]any)
	if !hasItems || force {
		fresh, err := a.getNodeData(ctx, node.DrivewsID(), node.Data["shareID"])
		if err != nil {
			return nil, err
		}
		// Never mutate cached DriveNode.Data in place (avoids data races on concurrent refreshes).
		rawItems, hasItems = fresh["items"].([]any)
		if !hasItems {
			return nil, fmt.Errorf("no items in folder %s (status=%v)", node.Name(), fresh["status"])
		}
	}
	out := make([]*DriveNode, 0, len(rawItems))
	for i, raw := range rawItems {
		m, ok := raw.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("malformed remote folder listing for %s: item[%d] is not an object", node.Name(), i)
		}
		out = append(out, &DriveNode{Data: m})
	}
	return out, nil
}

func (a *DriveAdapter) findChild(ctx context.Context, parent *DriveNode, name string, force bool) (*DriveNode, error) {
	children, err := a.getNodeChildren(ctx, parent, force)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var match *DriveNode
	for _, child := range children {
		if child.Name() == name {
			if match != nil {
				return nil, fmt.Errorf("ambiguous remote name %q in %q", name, parent.Name())
			}
			match = child
		}
	}
	return match, nil
}

func (a *DriveAdapter) resolveNode(ctx context.Context, relPath string, refreshRoot bool) (*DriveNode, error) {
	norm := strings.Trim(relPath, "/")
	current, err := a.getRoot(ctx, refreshRoot)
	if err != nil {
		return nil, err
	}
	if norm == "" {
		return current, nil
	}
	for _, part := range strings.Split(norm, "/") {
		child, err := a.findChild(ctx, current, part, false)
		if err != nil {
			return nil, err
		}
		if child == nil {
			return nil, nil
		}
		current = child
	}
	a.setCachedNode(norm, current)
	return current, nil
}

// ListDir lists direct children of a remote folder (used by `icloud-sync ls` and `du`).
func (a *DriveAdapter) ListDir(ctx context.Context, relPath string) ([]models.RemoteItem, error) {
	node, err := a.resolveNode(ctx, relPath, true)
	if err != nil {
		return nil, err
	}
	if node == nil {
		disp := relPath
		if disp == "" {
			disp = "/"
		}
		return nil, fmt.Errorf("remote path not found: %s: %w", disp, os.ErrNotExist)
	}
	norm := strings.Trim(relPath, "/")
	if node.Type() == "file" {
		return []models.RemoteItem{nodeToRemoteItem(norm, node)}, nil
	}
	children, err := a.getNodeChildren(ctx, node, true)
	if err != nil {
		return nil, err
	}
	items := make([]models.RemoteItem, 0, len(children))
	for _, child := range children {
		if child.Type() == "trash" {
			continue
		}
		if child.Type() == "unknown" {
			return nil, fmt.Errorf("incomplete remote item metadata (missing type) for %q", child.Name())
		}
		if !child.HasRawName() {
			return nil, fmt.Errorf("incomplete remote item metadata (missing name) for %q", child.DrivewsID())
		}
		name := child.Name()
		if !isSafePathSegment(name) {
			slog.Warn("skipping remote item with unsafe name", "name", name)
			continue
		}
		childRel := name
		if norm != "" {
			childRel = norm + "/" + childRel
		}
		items = append(items, nodeToRemoteItem(childRel, child))
	}
	sort.Slice(items, func(i, j int) bool {
		if (items[i].ItemType != models.ItemTypeFolder) != (items[j].ItemType != models.ItemTypeFolder) {
			return items[i].ItemType == models.ItemTypeFolder
		}
		return strings.ToLower(items[i].RelPath) < strings.ToLower(items[j].RelPath)
	})
	return items, nil
}

// ListRootEntries fetches only the direct top-level items in iCloud Drive (1 API call).
func (a *DriveAdapter) ListRootEntries(ctx context.Context, pathFilter *ignore.PathFilter) (map[string]models.RemoteItem, error) {
	a.clearNodeCache()
	root, err := a.getRoot(ctx, true)
	if err != nil {
		return nil, err
	}
	children, err := a.getNodeChildren(ctx, root, false)
	if err != nil {
		return nil, err
	}
	out := make(map[string]models.RemoteItem, len(children))
	for _, child := range children {
		if child.Type() == "trash" {
			continue
		}
		if child.Type() == "unknown" {
			return nil, fmt.Errorf("incomplete remote item metadata (missing type) for %q", child.Name())
		}
		if !child.HasRawName() {
			return nil, fmt.Errorf("incomplete remote item metadata (missing name) for %q", child.DrivewsID())
		}
		name := child.Name()
		if !isSafePathSegment(name) {
			slog.Warn("skipping remote item with unsafe name", "name", name)
			continue
		}
		isFolder := child.Type() == "folder" || child.Type() == "app_library"
		if !pathFilter.ShouldSync(name, isFolder) {
			continue
		}
		if _, exists := out[name]; exists {
			return nil, fmt.Errorf("ambiguous remote path %q", name)
		}
		a.setCachedNode(name, child)
		out[name] = nodeToRemoteItem(name, child)
	}
	return out, nil
}

// ListDirectChildren fetches direct children of a single remote folder (1 API call).
func (a *DriveAdapter) ListDirectChildren(ctx context.Context, relPath string, pathFilter *ignore.PathFilter) (map[string]models.RemoteItem, error) {
	norm := strings.Trim(relPath, "/")
	node := a.getCachedNode(norm)
	if node == nil {
		var err error
		node, err = a.resolveNode(ctx, norm, false)
		if err != nil {
			return nil, err
		}
	}
	if node == nil {
		return map[string]models.RemoteItem{}, nil
	}
	children, err := a.getNodeChildren(ctx, node, true)
	if err != nil {
		return nil, err
	}
	out := make(map[string]models.RemoteItem, len(children))
	for _, child := range children {
		if child.Type() == "trash" {
			continue
		}
		if child.Type() == "unknown" {
			return nil, fmt.Errorf("incomplete remote item metadata (missing type) for %q", child.Name())
		}
		if !child.HasRawName() {
			return nil, fmt.Errorf("incomplete remote item metadata (missing name) for %q", child.DrivewsID())
		}
		name := child.Name()
		if !isSafePathSegment(name) {
			slog.Warn("skipping remote item with unsafe name", "name", name)
			continue
		}
		childRel := name
		if norm != "" {
			childRel = norm + "/" + name
		}
		isFolder := child.Type() == "folder" || child.Type() == "app_library"
		if !pathFilter.ShouldSync(childRel, isFolder) {
			continue
		}
		if _, exists := out[childRel]; exists {
			return nil, fmt.Errorf("ambiguous remote path %q", childRel)
		}
		a.setCachedNode(childRel, child)
		out[childRel] = nodeToRemoteItem(childRel, child)
	}
	return out, nil
}

func buildBaselineChildrenIndex(baseline map[string]state.SyncRecord) map[string][]state.SyncRecord {
	byParent := make(map[string][]state.SyncRecord)
	for relPath, rec := range baseline {
		parent := ""
		if idx := strings.LastIndex(relPath, "/"); idx >= 0 {
			parent = relPath[:idx]
		}
		byParent[parent] = append(byParent[parent], rec)
	}
	return byParent
}

func (a *DriveAdapter) hydrateCachedSubtree(
	folderRel string,
	baselineChildren map[string][]state.SyncRecord,
	pathFilter *ignore.PathFilter,
	items map[string]models.RemoteItem,
) {
	queue := []string{folderRel}
	for len(queue) > 0 {
		parentRel := queue[0]
		queue = queue[1:]
		for _, rec := range baselineChildren[parentRel] {
			isDir := rec.ItemType == models.ItemTypeFolder
			if !pathFilter.ShouldSync(rec.RelPath, isDir) {
				continue
			}
			var remID, drivewsID string
			if rec.RemoteID != nil {
				remID = *rec.RemoteID
			}
			if rec.RemoteDrivewsID != nil {
				drivewsID = *rec.RemoteDrivewsID
			}
			var sz int64
			if rec.RemoteSize != nil {
				sz = *rec.RemoteSize
			}
			var mt float64
			if rec.RemoteMtime != nil {
				mt = *rec.RemoteMtime
			}
			items[rec.RelPath] = models.RemoteItem{
				RelPath:   rec.RelPath,
				ItemType:  rec.ItemType,
				RemoteID:  remID,
				DrivewsID: drivewsID,
				ETag:      rec.RemoteETag,
				Size:      sz,
				Mtime:     mt,
				Zone:      cloudDocsZone,
			}
			if isDir {
				queue = append(queue, rec.RelPath)
			}
		}
	}
}

type pendingFolder struct {
	relPath string
	node    *DriveNode
}

// ListSubtree scans a single remote folder subtree (including the root folder itself).
func (a *DriveAdapter) ListSubtree(
	ctx context.Context,
	rootRelPath string,
	pathFilter *ignore.PathFilter,
	opts engine.ListTreeOptions,
) (map[string]models.RemoteItem, error) {
	norm := strings.Trim(rootRelPath, "/")
	node := a.getCachedNode(norm)
	if node == nil {
		var err error
		node, err = a.resolveNode(ctx, norm, false)
		if err != nil {
			return nil, err
		}
	}
	if node == nil {
		return map[string]models.RemoteItem{}, nil
	}

	rootItem := nodeToRemoteItem(norm, node)
	items := map[string]models.RemoteItem{norm: rootItem}
	a.setCachedNode(norm, node)

	if rootItem.ItemType != models.ItemTypeFolder {
		return items, nil
	}
	if rootItem.DirectChildrenCount != nil && *rootItem.DirectChildrenCount == 0 {
		a.statsMu.Lock()
		a.LastScanEmptyFolders++
		a.statsMu.Unlock()
		return items, nil
	}

	useFastCache := len(opts.FolderCache) > 0 && len(opts.CachedBaseline) > 0
	var baselineChildren map[string][]state.SyncRecord
	if useFastCache {
		baselineChildren = buildBaselineChildrenIndex(opts.CachedBaseline)
		if cached, ok := opts.FolderCache[norm]; ok && engine.FolderFingerprintMatches(rootItem, cached) {
			a.statsMu.Lock()
			a.LastScanSkippedFolders++
			a.statsMu.Unlock()
			a.hydrateCachedSubtree(norm, baselineChildren, pathFilter, items)
			if opts.OnProgress != nil {
				opts.OnProgress(1, len(items), norm)
			}
			return items, nil
		}
	}

	return a.bfsScan(ctx, []pendingFolder{{norm, node}}, items, pathFilter, opts, baselineChildren, useFastCache, 0, nil)
}

// ListTree traverses iCloud Drive using weight-aware batched BFS with empty & incremental skips.
func (a *DriveAdapter) ListTree(
	ctx context.Context,
	pathFilter *ignore.PathFilter,
	opts engine.ListTreeOptions,
) (map[string]models.RemoteItem, error) {
	a.clearNodeCache()
	a.statsMu.Lock()
	a.LastScanSkippedFolders = 0
	a.LastScanEmptyFolders = 0
	a.statsMu.Unlock()

	root, err := a.getRoot(ctx, true)
	if err != nil {
		return nil, err
	}
	items := make(map[string]models.RemoteItem)
	useFastCache := len(opts.FolderCache) > 0 && len(opts.CachedBaseline) > 0
	var baselineChildren map[string][]state.SyncRecord
	if useFastCache {
		baselineChildren = buildBaselineChildrenIndex(opts.CachedBaseline)
	}

	if rawItems, ok := root.Data["items"].([]any); ok {
		if opts.OnProgress != nil {
			opts.OnProgress(1, 0, "/")
		}
		seen := make(map[string]struct{})
		if rid := root.DrivewsID(); rid != "" {
			seen[rid] = struct{}{}
		}
		var pending []pendingFolder
		if err := a.ingestRawChildren("", rawItems, pathFilter, items, &pending, seen, opts.FolderCache, baselineChildren, useFastCache); err != nil {
			return nil, err
		}
		if len(pending) == 0 {
			if opts.OnProgress != nil {
				opts.OnProgress(1, len(items), "/")
			}
			return items, nil
		}
		return a.bfsScan(ctx, pending, items, pathFilter, opts, baselineChildren, useFastCache, 1, seen)
	}

	return a.bfsScan(ctx, []pendingFolder{{"", root}}, items, pathFilter, opts, baselineChildren, useFastCache, 0, nil)
}

func (a *DriveAdapter) ingestRawChildren(
	prefix string,
	rawChildren []any,
	pathFilter *ignore.PathFilter,
	items map[string]models.RemoteItem,
	pending *[]pendingFolder,
	seen map[string]struct{},
	folderCache map[string]state.FolderFingerprint,
	baselineChildren map[string][]state.SyncRecord,
	useFastCache bool,
) error {
	for i, raw := range rawChildren {
		m, ok := raw.(map[string]any)
		if !ok {
			folderName := prefix
			if folderName == "" {
				folderName = "/"
			}
			return fmt.Errorf("malformed remote folder listing for %s: item[%d] is not an object", folderName, i)
		}
		child := &DriveNode{Data: m}
		if child.Type() == "trash" {
			continue
		}
		if child.Type() == "unknown" {
			return fmt.Errorf("incomplete remote item metadata (missing type) for %q", child.Name())
		}
		if !child.HasRawName() {
			return fmt.Errorf("incomplete remote item metadata (missing name) for %q", child.DrivewsID())
		}
		name := child.Name()
		if !isSafePathSegment(name) {
			slog.Warn("skipping remote item with unsafe name", "name", name)
			continue
		}
		relPath := name
		if prefix != "" {
			relPath = prefix + "/" + name
		}
		isFolder := child.Type() == "folder" || child.Type() == "app_library"
		if !pathFilter.ShouldSync(relPath, isFolder) {
			continue
		}
		if _, exists := items[relPath]; exists {
			return fmt.Errorf("ambiguous remote path %q", relPath)
		}
		remItem := nodeToRemoteItem(relPath, child)
		a.setCachedNode(relPath, child)
		items[relPath] = remItem
		if isFolder {
			if remItem.DirectChildrenCount != nil && *remItem.DirectChildrenCount == 0 {
				a.statsMu.Lock()
				a.LastScanEmptyFolders++
				a.statsMu.Unlock()
				continue
			}
			if useFastCache {
				if cached, ok := folderCache[relPath]; ok && engine.FolderFingerprintMatches(remItem, cached) {
					a.statsMu.Lock()
					a.LastScanSkippedFolders++
					a.statsMu.Unlock()
					a.hydrateCachedSubtree(relPath, baselineChildren, pathFilter, items)
					continue
				}
			}
			cid := child.DrivewsID()
			if cid != "" {
				if _, exists := seen[cid]; exists {
					return fmt.Errorf("duplicate remote folder identity at %q", relPath)
				}
				seen[cid] = struct{}{}
			}
			*pending = append(*pending, pendingFolder{relPath, child})
		}
	}
	return nil
}

func (a *DriveAdapter) popWeightedBatch(pending *[]pendingFolder) []pendingFolder {
	var batch []pendingFolder
	totalChildren := 0
	for len(*pending) > 0 && len(batch) < a.ScanBatchSize {
		pf := (*pending)[0]
		weight := 10
		if w := optInt(pf.node.Data["directChildrenCount"]); w != nil && *w > 0 {
			weight = *w
		}
		if len(batch) > 0 && (totalChildren+weight) > a.BatchMaxChildren {
			break
		}
		*pending = (*pending)[1:]
		batch = append(batch, pf)
		totalChildren += weight
	}
	return batch
}

type batchEntryResult struct {
	prefix string
	node   *DriveNode
	data   map[string]any
}

func (a *DriveAdapter) fetchFoldersBatch(
	ctx context.Context,
	batch []pendingFolder,
	onStatus engine.StatusCallback,
) ([]batchEntryResult, error) {
	payload := make([]map[string]any, 0, len(batch))
	for _, pf := range batch {
		entry := map[string]any{
			"drivewsid":   pf.node.DrivewsID(),
			"partialData": false,
		}
		if sid := pf.node.Data["shareID"]; sid != nil {
			entry["shareID"] = sid
		}
		payload = append(payload, entry)
	}

	isMulti := len(batch) > 1
	timeout := defaultRequestTimeout
	maxAttempts := 3
	if isMulti {
		timeout = defaultBatchTimeout
		maxAttempts = 1
	}

	rawResults, err := withRetry(ctx, maxAttempts, 2*time.Second, func() ([]map[string]any, error) {
		return a.retrieveFolders(ctx, payload, timeout)
	})
	if err != nil {
		if errors.Is(err, models.ErrAuthRequired) || errors.Is(err, models.ErrRateLimited) || errors.Is(err, context.Canceled) {
			return nil, err
		}
		if !isMulti {
			// Never silently treat an unreadable folder as empty (which could trigger false local deletes).
			return nil, fmt.Errorf("failed to fetch remote folder %s: %w", batch[0].relPath, err)
		}
		mid := len(batch) / 2
		msg := fmt.Sprintf("Splitting slow/failed batch (%d -> %d+%d): %v", len(batch), mid, len(batch)-mid, err)
		slog.Warn(msg)
		if onStatus != nil {
			onStatus(msg)
		}
		left, err := a.fetchFoldersBatch(ctx, batch[:mid], onStatus)
		if err != nil {
			return nil, err
		}
		right, err := a.fetchFoldersBatch(ctx, batch[mid:], onStatus)
		if err != nil {
			return nil, err
		}
		return append(left, right...), nil
	}

	byID := make(map[string]map[string]any, len(rawResults))
	for _, entry := range rawResults {
		if id, ok := entry["drivewsid"].(string); ok && id != "" {
			byID[id] = entry
		}
	}

	matched := make([]batchEntryResult, 0, len(batch))
	missingOrIncomplete := false
	var singleErr error
	for _, pf := range batch {
		nodeData := byID[pf.node.DrivewsID()]
		if nodeData == nil {
			missingOrIncomplete = true
			singleErr = fmt.Errorf("incomplete remote folder listing for %s (missing drivewsid match)", pf.relPath)
			break
		}
		if stErr := validateFolderEntryStatus(nodeData, pf.node.DrivewsID()); stErr != nil {
			missingOrIncomplete = true
			singleErr = fmt.Errorf("invalid remote folder status for %s: %w", pf.relPath, stErr)
			break
		}
		if _, hasItems := nodeData["items"].([]any); !hasItems {
			missingOrIncomplete = true
			singleErr = fmt.Errorf("incomplete remote folder listing for %s (missing items array)", pf.relPath)
			break
		}
		matched = append(matched, batchEntryResult{prefix: pf.relPath, node: pf.node, data: nodeData})
	}
	if missingOrIncomplete {
		if isMulti {
			mid := len(batch) / 2
			msg := fmt.Sprintf("Splitting incomplete batch (%d -> %d+%d)", len(batch), mid, len(batch)-mid)
			slog.Warn(msg)
			if onStatus != nil {
				onStatus(msg)
			}
			left, err := a.fetchFoldersBatch(ctx, batch[:mid], onStatus)
			if err != nil {
				return nil, err
			}
			right, err := a.fetchFoldersBatch(ctx, batch[mid:], onStatus)
			if err != nil {
				return nil, err
			}
			return append(left, right...), nil
		}
		// Single folder returned RETRY or incomplete data: retry cleanly via getNodeData if RETRY.
		var apiErr *APIError
		if errors.As(singleErr, &apiErr) && strings.EqualFold(apiErr.Code, "RETRY") {
			fresh, err := a.getNodeData(ctx, batch[0].node.DrivewsID(), batch[0].node.Data["shareID"])
			if err == nil {
				if _, hasItems := fresh["items"].([]any); hasItems {
					return []batchEntryResult{{prefix: batch[0].relPath, node: batch[0].node, data: fresh}}, nil
				}
			}
		}
		return nil, singleErr
	}
	return matched, nil
}

func (a *DriveAdapter) bfsScan(
	ctx context.Context,
	initialPending []pendingFolder,
	items map[string]models.RemoteItem,
	pathFilter *ignore.PathFilter,
	opts engine.ListTreeOptions,
	baselineChildren map[string][]state.SyncRecord,
	useFastCache bool,
	initialFoldersScanned int,
	seen map[string]struct{},
) (map[string]models.RemoteItem, error) {
	if seen == nil {
		seen = make(map[string]struct{})
	}
	pending := make([]pendingFolder, 0, len(initialPending))
	for _, pf := range initialPending {
		if id := pf.node.DrivewsID(); id != "" {
			seen[id] = struct{}{}
		}
		pending = append(pending, pf)
	}

	foldersScanned := initialFoldersScanned
	type batchResp struct {
		entries []batchEntryResult
		err     error
	}
	resultsCh := make(chan batchResp, a.ScanWorkers)
	inFlight := 0

	for len(pending) > 0 || inFlight > 0 {
		for len(pending) > 0 && inFlight < a.ScanWorkers {
			batch := a.popWeightedBatch(&pending)
			inFlight++
			go func(b []pendingFolder) {
				entries, err := a.fetchFoldersBatch(ctx, b, opts.OnStatus)
				resultsCh <- batchResp{entries: entries, err: err}
			}(batch)
		}

		resp := <-resultsCh
		inFlight--
		if resp.err != nil {
			// Drain remaining in-flight goroutines before returning.
			for inFlight > 0 {
				<-resultsCh
				inFlight--
			}
			return nil, resp.err
		}

		lastPath := "/"
		for _, entry := range resp.entries {
			foldersScanned++
			if entry.prefix != "" {
				lastPath = entry.prefix
			} else {
				lastPath = "/"
			}
			if entry.data == nil {
				for inFlight > 0 {
					<-resultsCh
					inFlight--
				}
				return nil, fmt.Errorf("missing folder details for remote folder %s", lastPath)
			}
			rawItems, ok := entry.data["items"].([]any)
			if !ok {
				for inFlight > 0 {
					<-resultsCh
					inFlight--
				}
				return nil, fmt.Errorf("missing items list for remote folder %s", lastPath)
			}
			merged := make(map[string]any, len(entry.node.Data)+len(entry.data))
			for k, v := range entry.node.Data {
				merged[k] = v
			}
			for k, v := range entry.data {
				merged[k] = v
			}
			updatedNode := &DriveNode{Data: merged}
			if entry.prefix != "" {
				a.setCachedNode(entry.prefix, updatedNode)
			}
			if err := a.ingestRawChildren(entry.prefix, rawItems, pathFilter, items, &pending, seen, opts.FolderCache, baselineChildren, useFastCache); err != nil {
				for inFlight > 0 {
					<-resultsCh
					inFlight--
				}
				return nil, err
			}
		}
		if opts.OnProgress != nil {
			opts.OnProgress(foldersScanned, len(items), lastPath)
		}
	}

	return items, nil
}

// DownloadToFile streams a remote file directly into an already-opened staging file descriptor,
// avoiding any path resolution inside the caller's sync root.
func (a *DriveAdapter) DownloadToFile(ctx context.Context, remote models.RemoteItem, dst *os.File) error {
	if dst == nil {
		return fmt.Errorf("nil destination file for %s", remote.RelPath)
	}
	node := a.getCachedNode(remote.RelPath)
	if node == nil {
		var err error
		node, err = a.resolveNode(ctx, remote.RelPath, false)
		if err != nil {
			return err
		}
	}
	if node == nil {
		return fmt.Errorf("remote file not found: %s: %w", remote.RelPath, os.ErrNotExist)
	}

	// Handle 0-byte files directly without issuing extra API calls that Apple rejects with 400/500.
	sz := optInt64(node.Data["size"])
	if sz != nil && *sz == 0 {
		if err := dst.Truncate(0); err != nil {
			return err
		}
		if _, err := dst.Seek(0, io.SeekStart); err != nil {
			return err
		}
		return dst.Sync()
	}

	// Always require a valid asset lookup and download when size is omitted or > 0;
	// never fabricate a 0-byte file on HTTP 400/500 lookup errors.
	_, err := withRetry(ctx, 4, 2*time.Second, func() (struct{}, error) {
		dlURL, isPackage, err := a.getDownloadURL(ctx, node)
		if err != nil {
			return struct{}{}, err
		}
		var expectedSize *int64
		if !isPackage && sz != nil {
			expectedSize = sz
		}
		return struct{}{}, a.streamURLToOpenFile(ctx, dlURL, dst, expectedSize)
	})
	return err
}

// DownloadFile downloads a remote file atomically to destPath.
func (a *DriveAdapter) DownloadFile(ctx context.Context, remote models.RemoteItem, destPath string) error {
	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return err
	}
	tmpPath := filepath.Join(filepath.Dir(destPath), ".icloud-sync-tmp-"+uuid.New().String())
	out, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_RDWR|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	if err := a.DownloadToFile(ctx, remote, out); err != nil {
		_ = out.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

func (a *DriveAdapter) streamURLToOpenFile(ctx context.Context, dlURL string, out *os.File, expectedSize *int64) error {
	if err := out.Truncate(0); err != nil {
		return err
	}
	if _, err := out.Seek(0, io.SeekStart); err != nil {
		return err
	}
	resp, err := a.Client.Session().DoStream(ctx, http.MethodGet, dlURL, RequestOptions{
		Params:         a.Client.ParamsCopy(),
		AllowRedirects: true,
	})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return &APIError{StatusCode: resp.StatusCode, Reason: parseErrorReason(body, resp.Status), Body: body}
	}
	var src io.Reader = resp.Body
	limit, hasLimit := engine.MaxDownloadBytesFromContext(ctx)
	if hasLimit {
		src = io.LimitReader(resp.Body, limit+1)
	}
	written, err := io.Copy(out, src)
	if err != nil {
		_ = out.Truncate(0)
		return err
	}
	if hasLimit && written > limit {
		_ = out.Truncate(0)
		return fmt.Errorf("remote download exceeded max_file_size_mb limit (%d bytes)", limit)
	}
	if resp.ContentLength >= 0 && written != resp.ContentLength {
		_ = out.Truncate(0)
		return fmt.Errorf("short download (%d of %d Content-Length bytes): %w", written, resp.ContentLength, io.ErrUnexpectedEOF)
	}
	if expectedSize != nil && *expectedSize > 0 && written != *expectedSize {
		_ = out.Truncate(0)
		return fmt.Errorf("short download (%d of %d expected remote bytes): %w", written, *expectedSize, io.ErrUnexpectedEOF)
	}
	return out.Sync()
}

func (a *DriveAdapter) getDownloadURL(ctx context.Context, node *DriveNode) (string, bool, error) {
	params := a.Client.ParamsCopy()
	params["document_id"] = node.DocwsID()
	endpoint := fmt.Sprintf("%s/ws/%s/download/by_id", a.documentRoot, url.PathEscape(node.Zone()))
	if owner := node.OwnerRecordName(); owner != "" {
		endpoint += "/" + url.PathEscape(owner)
	}
	resp, err := a.Client.Session().Do(ctx, http.MethodGet, endpoint, RequestOptions{
		Params:         params,
		AllowRedirects: true,
		Timeout:        defaultRequestTimeout,
	})
	if err != nil {
		return "", false, err
	}
	defer resp.Body.Close()
	body, err := readBoundedBody(resp.Body, maxMetaResponseBytes)
	if err != nil {
		return "", false, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", false, &APIError{StatusCode: resp.StatusCode, Reason: parseErrorReason(body, resp.Status), Body: body}
	}
	var parsed struct {
		DataToken    *struct{ URL string `json:"url"` } `json:"data_token"`
		PackageToken *struct{ URL string `json:"url"` } `json:"package_token"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", false, err
	}
	dlURL := ""
	isPackage := false
	if parsed.DataToken != nil && parsed.DataToken.URL != "" {
		dlURL = parsed.DataToken.URL
	} else if parsed.PackageToken != nil && parsed.PackageToken.URL != "" {
		dlURL = parsed.PackageToken.URL
		isPackage = true
	}
	if dlURL == "" {
		return "", false, fmt.Errorf("download response missing data_token and package_token")
	}
	if err := a.validateTransferURL(dlURL); err != nil {
		return "", false, err
	}
	return dlURL, isPackage, nil
}

// Mkdir ensures remote folder relPath exists (creating parents if needed).
func (a *DriveAdapter) Mkdir(ctx context.Context, relPath string) (models.RemoteItem, error) {
	norm := strings.Trim(relPath, "/")
	parts := strings.Split(norm, "/")
	current, err := a.getRoot(ctx, false)
	if err != nil {
		return models.RemoteItem{}, err
	}
	built := ""
	for _, part := range parts {
		if part == "" {
			continue
		}
		if built == "" {
			built = part
		} else {
			built += "/" + part
		}
		if cached := a.getCachedNode(built); cached != nil && (cached.Type() == "folder" || cached.Type() == "app_library") {
			current = cached
			continue
		}
		existing, err := a.findChild(ctx, current, part, false)
		if err != nil {
			return models.RemoteItem{}, err
		}
		if existing == nil {
			_, err := withRetry(ctx, 4, 2*time.Second, func() (struct{}, error) {
				return struct{}{}, a.createFolder(ctx, current.DrivewsID(), part)
			})
			if err != nil {
				return models.RemoteItem{}, err
			}
			existing, err = a.findChild(ctx, current, part, true)
			if err != nil {
				return models.RemoteItem{}, err
			}
		}
		if existing == nil {
			return models.RemoteItem{}, fmt.Errorf("created remote folder %q but could not resolve it", built)
		}
		if existing.Type() != "folder" && existing.Type() != "app_library" {
			return models.RemoteItem{}, fmt.Errorf("%w: remote path %q is occupied by a %s", models.ErrRemoteChanged, built, existing.Type())
		}
		a.setCachedNode(built, existing)
		current = existing
	}
	return nodeToRemoteItem(norm, current), nil
}

func (a *DriveAdapter) createFolder(ctx context.Context, parentDrivewsID, name string) error {
	payload := map[string]any{
		"destinationDrivewsId": parentDrivewsID,
		"folders": []map[string]string{
			{
				"clientId": fmt.Sprintf("FOLDER::UNKNOWN_ZONE::TempId-%s", uuid.New().String()),
				"name":     name,
			},
		},
	}
	resp, err := a.Client.Session().Do(ctx, http.MethodPost, a.driveRoot+"/createFolders", RequestOptions{
		Params:         a.Client.ParamsCopy(),
		JSONBody:       payload,
		ContentType:    "plain/text",
		AllowRedirects: true,
		Timeout:        defaultRequestTimeout,
	})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := readBoundedBody(resp.Body, maxMetaResponseBytes)
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &APIError{StatusCode: resp.StatusCode, Reason: parseErrorReason(body, resp.Status), Body: body}
	}
	return nil
}

// UploadFile uploads localPath to relPath, replacing any existing remote file cleanly with rollback recovery.
func (a *DriveAdapter) UploadFile(ctx context.Context, relPath, localPath string, existing *models.RemoteItem) (models.RemoteItem, error) {
	norm := strings.Trim(relPath, "/")
	parentKey := path.Dir(norm)
	if parentKey == "." || parentKey == "/" {
		parentKey = ""
	}
	filename := path.Base(norm)

	mu := a.getParentLock(parentKey)
	mu.Lock()
	defer mu.Unlock()

	var parentNode *DriveNode
	if parentKey == "" {
		var err error
		parentNode, err = a.getRoot(ctx, false)
		if err != nil {
			return models.RemoteItem{}, err
		}
	} else {
		parentNode = a.getCachedNode(parentKey)
		if parentNode == nil {
			if _, err := a.Mkdir(ctx, parentKey); err != nil {
				return models.RemoteItem{}, err
			}
			parentNode = a.getCachedNode(parentKey)
		}
		if parentNode == nil {
			return models.RemoteItem{}, fmt.Errorf("could not resolve remote parent folder %q", parentKey)
		}
	}

	var oldNode *DriveNode
	if existing != nil {
		oldNode = a.getCachedNode(norm)
		if oldNode == nil {
			var findErr error
			oldNode, findErr = a.findChild(ctx, parentNode, filename, true)
			if findErr != nil {
				return models.RemoteItem{}, findErr
			}
		}
	} else {
		var findErr error
		oldNode, findErr = a.findChild(ctx, parentNode, filename, true)
		if findErr != nil {
			return models.RemoteItem{}, findErr
		}
		if oldNode != nil {
			return models.RemoteItem{}, fmt.Errorf("%w: remote item %q appeared after scan; refusing to overwrite", models.ErrRemoteChanged, norm)
		}
	}

	// Verify local source exists and is a regular file (never following symlinks) BEFORE modifying or trashing any remote file.
	st, err := os.Lstat(localPath)
	if err != nil {
		return models.RemoteItem{}, err
	}
	if !st.Mode().IsRegular() {
		return models.RemoteItem{}, fmt.Errorf("upload source %q is not a regular file", localPath)
	}

	var trashedID, trashedETag string
	if oldNode != nil && oldNode.Type() == "file" {
		if existing == nil || existing.DrivewsID == "" || existing.ETag == nil || *existing.ETag == "" {
			return models.RemoteItem{}, fmt.Errorf("%w: upload replacement for %q requires planned remote drivewsid and etag", models.ErrRemoteChanged, norm)
		}
		if oldNode.DrivewsID() != existing.DrivewsID {
			return models.RemoteItem{}, fmt.Errorf("%w: remote %q drivewsid changed (%q -> %q)", models.ErrRemoteChanged, norm, existing.DrivewsID, oldNode.DrivewsID())
		}
		if curETag := oldNode.ETag(); curETag != nil && *curETag != "" && *curETag != *existing.ETag {
			return models.RemoteItem{}, fmt.Errorf("%w: remote %q etag changed (%q -> %q)", models.ErrRemoteChanged, norm, *existing.ETag, *curETag)
		}
		if err := ctx.Err(); err != nil {
			return models.RemoteItem{}, err
		}

		pinnedID := existing.DrivewsID
		pinnedETag := *existing.ETag
		respData, err := withRetry(ctx, 4, 2*time.Second, func() (map[string]any, error) {
			if cerr := ctx.Err(); cerr != nil {
				return nil, cerr
			}
			// Detach the in-flight trash HTTP call from caller cancellation so if Apple completes
			// the trash just as ctx cancels, we still receive the response needed to recover it.
			trashCtx, trashCancel := context.WithTimeout(context.WithoutCancel(ctx), defaultRequestTimeout)
			defer trashCancel()
			return a.moveItemToTrash(trashCtx, pinnedID, pinnedETag)
		})
		if err != nil {
			return models.RemoteItem{}, err
		}
		trashedID = pinnedID
		trashedETag = pinnedETag
		if items, ok := respData["items"].([]any); ok && len(items) > 0 {
			if first, ok := items[0].(map[string]any); ok {
				if id, ok := first["drivewsid"].(string); ok && id != "" {
					trashedID = id
				}
				if et, ok := first["etag"].(string); ok && et != "" {
					trashedETag = et
				}
			}
		}
	}

	recoverPrevious := func() {
		if trashedID != "" && trashedETag != "" {
			// Detach from caller cancellation so an aborted upload still restores the previous remote copy.
			recCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
			defer cancel()
			if recErr := a.recoverFromTrash(recCtx, trashedID, trashedETag); recErr != nil {
				slog.Warn("failed to recover previous remote version from iCloud Trash", "path", norm, "err", recErr)
			}
		}
	}

	// If caller canceled while moveItemToTrash was in flight, immediately restore the trashed file.
	if err := ctx.Err(); err != nil {
		recoverPrevious()
		return models.RemoteItem{}, err
	}

	// Re-stat right before sending in case the file vanished or became a symlink while trashing the old version.
	if st2, statErr := os.Lstat(localPath); statErr != nil {
		recoverPrevious()
		return models.RemoteItem{}, statErr
	} else if !st2.Mode().IsRegular() {
		recoverPrevious()
		return models.RemoteItem{}, fmt.Errorf("upload source %q is no longer a regular file", localPath)
	} else {
		st = st2
	}

	committedDocID, err := withRetry(ctx, 4, 2*time.Second, func() (string, error) {
		return a.sendFile(ctx, parentNode.DocwsID(), parentNode.Zone(), localPath, filename, st)
	})
	if err != nil {
		recoverPrevious()
		return models.RemoteItem{}, err
	}

	matchesCommitted := func(n *DriveNode) bool {
		if n == nil || committedDocID == "" {
			return false
		}
		return n.DocwsID() == committedDocID || strings.HasSuffix(n.DrivewsID(), "::"+committedDocID)
	}

	uploadedNode, findErr := a.findChild(ctx, parentNode, filename, true)
	if findErr != nil {
		return models.RemoteItem{}, fmt.Errorf("upload committed for %q but post-upload folder lookup failed: %w", norm, findErr)
	}
	if !matchesCommitted(uploadedNode) {
		select {
		case <-ctx.Done():
			return models.RemoteItem{}, ctx.Err()
		case <-time.After(1500 * time.Millisecond):
		}
		uploadedNode, findErr = a.findChild(ctx, parentNode, filename, true)
		if findErr != nil {
			return models.RemoteItem{}, fmt.Errorf("upload committed for %q but post-upload folder lookup failed: %w", norm, findErr)
		}
	}
	if uploadedNode == nil {
		return models.RemoteItem{}, fmt.Errorf("upload committed for %q but replacement file could not be verified in remote folder", norm)
	}
	if !matchesCommitted(uploadedNode) {
		return models.RemoteItem{}, fmt.Errorf("%w: upload committed docID %q for %q, but remote folder returned unrelated item (docwsid=%q, drivewsid=%q)",
			models.ErrRemoteChanged, committedDocID, norm, uploadedNode.DocwsID(), uploadedNode.DrivewsID())
	}
	a.setCachedNode(norm, uploadedNode)
	return nodeToRemoteItem(norm, uploadedNode), nil
}

func (a *DriveAdapter) sendFile(ctx context.Context, folderDocID, zone, localPath, filename string, st os.FileInfo) (string, error) {
	token, err := a.getTokenFromCookie()
	if err != nil {
		return "", err
	}
	uploadParams := a.Client.ParamsCopy()
	uploadParams["token"] = token

	contentType := mime.TypeByExtension(filepath.Ext(filename))
	if idx := strings.Index(contentType, ";"); idx >= 0 {
		contentType = strings.TrimSpace(contentType[:idx])
	}

	// Step 1: Request upload URL from docws
	reqURL := fmt.Sprintf("%s/ws/%s/upload/web", a.documentRoot, url.PathEscape(zone))
	resp, err := a.Client.Session().Do(ctx, http.MethodPost, reqURL, RequestOptions{
		Params: uploadParams,
		JSONBody: map[string]any{
			"filename":     filename,
			"type":         "FILE",
			"content_type": contentType,
			"size":         st.Size(),
		},
		ContentType:    "plain/text",
		AllowRedirects: true,
		Timeout:        defaultRequestTimeout,
	})
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := readBoundedBody(resp.Body, maxMetaResponseBytes)
	if err != nil {
		return "", err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", &APIError{StatusCode: resp.StatusCode, Reason: parseErrorReason(body, resp.Status), Body: body}
	}
	var uploadEntries []struct {
		DocumentID string `json:"document_id"`
		URL        string `json:"url"`
	}
	if err := json.Unmarshal(body, &uploadEntries); err != nil || len(uploadEntries) == 0 {
		return "", fmt.Errorf("unexpected upload/web response: %s", parseErrorReason(body, "invalid JSON payload"))
	}
	docID := strings.TrimSpace(uploadEntries[0].DocumentID)
	if docID == "" {
		return "", fmt.Errorf("unexpected upload/web response: missing document_id")
	}
	contentURL := uploadEntries[0].URL
	if err := a.validateTransferURL(contentURL); err != nil {
		return "", err
	}

	// Step 2: Stream file contents via multipart POST to contentURL
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	mpContentType := mw.FormDataContentType()

	errCh := make(chan error, 1)
	go func() {
		f, err := os.OpenFile(localPath, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
		if err != nil {
			_ = pw.CloseWithError(err)
			errCh <- err
			return
		}
		defer f.Close()
		fi, err := f.Stat()
		if err != nil {
			_ = pw.CloseWithError(err)
			errCh <- err
			return
		}
		if !fi.Mode().IsRegular() {
			err := fmt.Errorf("upload source %q is not a regular file", localPath)
			_ = pw.CloseWithError(err)
			errCh <- err
			return
		}
		part, err := mw.CreateFormFile(filename, filename)
		if err != nil {
			_ = pw.CloseWithError(err)
			errCh <- err
			return
		}
		if _, err := io.Copy(part, f); err != nil {
			_ = pw.CloseWithError(err)
			errCh <- err
			return
		}
		if err := mw.Close(); err != nil {
			_ = pw.CloseWithError(err)
			errCh <- err
			return
		}
		_ = pw.Close()
		errCh <- nil
	}()

	upResp, err := a.Client.Session().DoStream(ctx, http.MethodPost, contentURL, RequestOptions{
		RawBody:        pr,
		ContentType:    mpContentType,
		AllowRedirects: true,
	})
	// If the request was rejected before the transport consumed the body,
	// release the multipart writer before waiting for it.
	_ = pr.Close()
	writeErr := <-errCh
	if err != nil {
		return "", err
	}
	defer upResp.Body.Close()
	upBody, err := readBoundedBody(upResp.Body, maxMetaResponseBytes)
	if err != nil {
		return "", err
	}
	if writeErr != nil {
		return "", writeErr
	}
	if upResp.StatusCode < 200 || upResp.StatusCode >= 300 {
		return "", &APIError{StatusCode: upResp.StatusCode, Reason: parseErrorReason(upBody, upResp.Status), Body: upBody}
	}

	var singleResp struct {
		SingleFile struct {
			FileChecksum      string `json:"fileChecksum"`
			WrappingKey       string `json:"wrappingKey"`
			ReferenceChecksum string `json:"referenceChecksum"`
			Size              int64  `json:"size"`
			Receipt           string `json:"receipt"`
		} `json:"singleFile"`
	}
	if err := json.Unmarshal(upBody, &singleResp); err != nil {
		return "", fmt.Errorf("failed to parse content upload response: %w", err)
	}

	// Step 3: Commit document metadata via update/documents
	dataBlock := map[string]any{
		"signature":           singleResp.SingleFile.FileChecksum,
		"wrapping_key":        singleResp.SingleFile.WrappingKey,
		"reference_signature": singleResp.SingleFile.ReferenceChecksum,
		"size":                singleResp.SingleFile.Size,
	}
	if singleResp.SingleFile.Receipt != "" {
		dataBlock["receipt"] = singleResp.SingleFile.Receipt
	}
	mtimeMs := st.ModTime().UnixMilli()
	updatePayload := map[string]any{
		"data":              dataBlock,
		"command":           "add_file",
		"create_short_guid": true,
		"document_id":       docID,
		"path": map[string]string{
			"starting_document_id": folderDocID,
			"path":                 filename,
		},
		"allow_conflict": true,
		"file_flags": map[string]bool{
			"is_writable":   true,
			"is_executable": false,
			"is_hidden":     false,
		},
		"mtime": mtimeMs,
		"btime": mtimeMs,
	}
	updResp, err := a.Client.Session().Do(ctx, http.MethodPost, fmt.Sprintf("%s/ws/%s/update/documents", a.documentRoot, url.PathEscape(zone)), RequestOptions{
		Params:         uploadParams,
		JSONBody:       updatePayload,
		ContentType:    "plain/text",
		AllowRedirects: true,
		Timeout:        defaultRequestTimeout,
	})
	if err != nil {
		return "", err
	}
	defer updResp.Body.Close()
	updBody, err := readBoundedBody(updResp.Body, maxMetaResponseBytes)
	if err != nil {
		return "", err
	}
	if updResp.StatusCode < 200 || updResp.StatusCode >= 300 {
		return "", &APIError{StatusCode: updResp.StatusCode, Reason: parseErrorReason(updBody, updResp.Status), Body: updBody}
	}
	if apiErr := checkJSONPayloadError(updResp.StatusCode, updBody); apiErr != nil {
		return "", apiErr
	}
	return docID, nil
}

// checkJSONPayloadError detects structured Apple error objects returned inside HTTP 200 JSON responses.
func checkJSONPayloadError(statusCode int, body []byte) error {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil
	}
	checkObj := func(m map[string]any) error {
		for _, k := range []string{"errorMessage", "errorReason", "reason", "error"} {
			if s, ok := m[k].(string); ok && s != "" {
				return &APIError{StatusCode: statusCode, Reason: s, Body: body}
			}
		}
		for _, k := range []string{"errorCode", "serverErrorCode"} {
			if v, ok := m[k]; ok && v != nil {
				switch t := v.(type) {
				case float64:
					if t != 0 {
						return &APIError{StatusCode: statusCode, Reason: fmt.Sprintf("API error code %.0f", t), Body: body}
					}
				case string:
					if t != "" && t != "0" && !strings.EqualFold(t, "OK") {
						return &APIError{StatusCode: statusCode, Reason: fmt.Sprintf("API error code %s", t), Body: body}
					}
				}
			}
		}
		if status, ok := m["status"].(string); ok && status != "" && !strings.EqualFold(status, "OK") && !strings.EqualFold(status, "SUCCESS") {
			return &APIError{StatusCode: statusCode, Reason: fmt.Sprintf("API status %s", status), Body: body}
		}
		return nil
	}
	var obj map[string]any
	if err := json.Unmarshal(trimmed, &obj); err == nil {
		return checkObj(obj)
	}
	var arr []map[string]any
	if err := json.Unmarshal(trimmed, &arr); err == nil {
		for _, item := range arr {
			if err := checkObj(item); err != nil {
				return err
			}
		}
	}
	return nil
}

// Delete removes or moves a remote item to iCloud Trash.
// - For folders, it refreshes the live remote folder first, refuses to delete if non-empty
//   (protecting ignored or newly created remote descendants), and uses the fresh ETag.
// - For files, it pins the delete strictly to the planned DrivewsID and ETag so a newer
//   replacement file at the same path can never be deleted.
func (a *DriveAdapter) Delete(ctx context.Context, remote models.RemoteItem, useTrash bool) error {
	node := a.getCachedNode(remote.RelPath)
	if node == nil {
		var err error
		node, err = a.resolveNode(ctx, remote.RelPath, false)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
	}
	if node == nil {
		slog.Info("remote item already absent; nothing to delete", "path", remote.RelPath)
		return nil
	}

	// Verify the resolved node matches the planned remote identity (prevents deleting a replacement item).
	if remote.DrivewsID != "" && node.DrivewsID() != remote.DrivewsID {
		return fmt.Errorf("%w: remote %s now has drivewsid %q (planned %q)", models.ErrRemoteChanged, remote.RelPath, node.DrivewsID(), remote.DrivewsID)
	}

	refreshFolder := func() (string, error) {
		fresh, err := a.getNodeData(ctx, node.DrivewsID(), node.Data["shareID"])
		if err != nil {
			return "", err
		}
		rawItems, hasItems := fresh["items"].([]any)
		if !hasItems {
			return "", fmt.Errorf("missing items list when verifying remote folder %s before delete", remote.RelPath)
		}
		// Never recursively delete a remote folder that still contains children (e.g. ignored or new remote files).
		nonTrashChildren := 0
		for i, raw := range rawItems {
			m, ok := raw.(map[string]any)
			if !ok {
				return "", fmt.Errorf("malformed remote folder listing for %s before delete: item[%d] is not an object", remote.RelPath, i)
			}
			child := &DriveNode{Data: m}
			if child.Type() != "trash" {
				nonTrashChildren++
			}
		}
		if nonTrashChildren > 0 {
			return "", fmt.Errorf("%w: %s still has %d remote child item(s)", models.ErrRemoteFolderNotEmpty, remote.RelPath, nonTrashChildren)
		}
		merged := make(map[string]any, len(node.Data)+len(fresh))
		for k, v := range node.Data {
			merged[k] = v
		}
		for k, v := range fresh {
			merged[k] = v
		}
		freshNode := &DriveNode{Data: merged}
		a.setCachedNode(remote.RelPath, freshNode)
		if et, ok := fresh["etag"].(string); ok && et != "" {
			return et, nil
		}
		return "", fmt.Errorf("%w: missing fresh etag for folder %q", models.ErrRemoteChanged, remote.RelPath)
	}

	etag := ""
	if remote.ItemType == models.ItemTypeFolder {
		freshETag, err := refreshFolder()
		if errors.Is(err, os.ErrNotExist) {
			a.cacheMu.Lock()
			delete(a.nodeCache, remote.RelPath)
			a.cacheMu.Unlock()
			return nil
		}
		if err != nil {
			return err
		}
		etag = freshETag
	} else {
		// Pin file deletes strictly to the planned DrivewsID and ETag; never fall back to a freshly fetched live ETag.
		if remote.DrivewsID == "" || remote.ETag == nil || *remote.ETag == "" {
			return fmt.Errorf("%w: remote file %s delete requires planned drivewsid and etag", models.ErrRemoteChanged, remote.RelPath)
		}
		if cur := node.ETag(); cur != nil && *cur != "" && *cur != *remote.ETag {
			return fmt.Errorf("%w: remote file %s etag changed (%q -> %q)", models.ErrRemoteChanged, remote.RelPath, *remote.ETag, *cur)
		}
		etag = *remote.ETag
	}

	doDelete := func(curETag string) error {
		_, err := withRetry(ctx, 4, 2*time.Second, func() (struct{}, error) {
			if useTrash {
				_, err := a.moveItemToTrash(ctx, node.DrivewsID(), curETag)
				return struct{}{}, err
			}
			return struct{}{}, a.deleteItem(ctx, node.DrivewsID(), curETag)
		})
		return err
	}

	err := doDelete(etag)
	if err != nil && remote.ItemType == models.ItemTypeFolder {
		// Only retry with refreshed ETag for folders (and re-verify emptiness!).
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.Code != "" {
			if freshETag, rerr := refreshFolder(); errors.Is(rerr, os.ErrNotExist) {
				err = nil
			} else if rerr != nil {
				err = rerr
			} else if freshETag != "" && freshETag != etag {
				err = doDelete(freshETag)
			}
		}
	}
	if err != nil {
		return err
	}
	a.cacheMu.Lock()
	delete(a.nodeCache, remote.RelPath)
	a.cacheMu.Unlock()
	return nil
}

func checkDriveMutationItemsStatus(statusCode int, body []byte, parsed map[string]any) error {
	items, ok := parsed["items"].([]any)
	if !ok {
		return nil
	}
	for _, raw := range items {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		st, _ := m["status"].(string)
		if st == "" || strings.EqualFold(st, "OK") || strings.EqualFold(st, "NOT_FOUND") {
			continue
		}
		return &APIError{
			StatusCode: statusCode,
			Code:       st,
			Reason:     fmt.Sprintf("iCloud drive mutation failed with item status %s", st),
			Body:       body,
		}
	}
	return nil
}

func (a *DriveAdapter) moveItemToTrash(ctx context.Context, nodeID, etag string) (map[string]any, error) {
	payload := map[string]any{
		"items": []map[string]string{
			{
				"drivewsid": nodeID,
				"etag":      etag,
				"clientId":  nodeID,
			},
		},
	}
	resp, err := a.Client.Session().Do(ctx, http.MethodPost, a.driveRoot+"/moveItemsToTrash", RequestOptions{
		Params:         a.Client.ParamsCopy(),
		JSONBody:       payload,
		AllowRedirects: true,
		Timeout:        defaultRequestTimeout,
	})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := readBoundedBody(resp.Body, maxMetaResponseBytes)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &APIError{StatusCode: resp.StatusCode, Reason: parseErrorReason(body, resp.Status), Body: body}
	}
	if topErr := checkJSONPayloadError(resp.StatusCode, body); topErr != nil {
		return nil, topErr
	}
	var out map[string]any
	if err := json.Unmarshal(body, &out); err == nil {
		if itemErr := checkDriveMutationItemsStatus(resp.StatusCode, body, out); itemErr != nil {
			return nil, itemErr
		}
	}
	return out, nil
}

func (a *DriveAdapter) deleteItem(ctx context.Context, nodeID, etag string) error {
	payload := map[string]any{
		"items": []map[string]string{
			{
				"drivewsid": nodeID,
				"etag":      etag,
				"clientId":  a.Client.Session().ClientID(),
			},
		},
	}
	resp, err := a.Client.Session().Do(ctx, http.MethodPost, a.driveRoot+"/deleteItems", RequestOptions{
		Params:         a.Client.ParamsCopy(),
		JSONBody:       payload,
		AllowRedirects: true,
		Timeout:        defaultRequestTimeout,
	})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := readBoundedBody(resp.Body, maxMetaResponseBytes)
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &APIError{StatusCode: resp.StatusCode, Reason: parseErrorReason(body, resp.Status), Body: body}
	}
	if topErr := checkJSONPayloadError(resp.StatusCode, body); topErr != nil {
		return topErr
	}
	var out map[string]any
	if err := json.Unmarshal(body, &out); err == nil {
		if itemErr := checkDriveMutationItemsStatus(resp.StatusCode, body, out); itemErr != nil {
			return itemErr
		}
	}
	return nil
}

func (a *DriveAdapter) recoverFromTrash(ctx context.Context, nodeID, etag string) error {
	payload := map[string]any{
		"items": []map[string]string{
			{
				"drivewsid": nodeID,
				"etag":      etag,
			},
		},
	}
	resp, err := a.Client.Session().Do(ctx, http.MethodPost, a.driveRoot+"/putBackItemsFromTrash", RequestOptions{
		Params:         a.Client.ParamsCopy(),
		JSONBody:       payload,
		AllowRedirects: true,
		Timeout:        defaultRequestTimeout,
	})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := readBoundedBody(resp.Body, maxMetaResponseBytes)
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &APIError{StatusCode: resp.StatusCode, Reason: parseErrorReason(body, resp.Status), Body: body}
	}
	if topErr := checkJSONPayloadError(resp.StatusCode, body); topErr != nil {
		return topErr
	}
	var out map[string]any
	if err := json.Unmarshal(body, &out); err == nil {
		if itemErr := checkDriveMutationItemsStatus(resp.StatusCode, body, out); itemErr != nil {
			return itemErr
		}
	}
	return nil
}

// Close releases idle HTTP connections held by the underlying iCloud session.
func (a *DriveAdapter) Close() error {
	if a != nil && a.Client != nil && a.Client.Session() != nil {
		a.Client.Session().CloseIdleConnections()
	}
	return nil
}

// Compile-time check that DriveAdapter satisfies StreamingDriveBackend.
var _ engine.StreamingDriveBackend = (*DriveAdapter)(nil)
