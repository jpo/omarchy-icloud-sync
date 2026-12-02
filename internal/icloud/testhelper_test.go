package icloud

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// AllowTestHTTPForSession enables loopback/HTTP test servers on a Session during unit tests only.
func AllowTestHTTPForSession(s *Session) {
	s.allowTestEndpoints = true
}

// NewTestDriveAdapter builds a DriveAdapter wired to an httptest.Server for unit testing.
func NewTestDriveAdapter(t *testing.T, srv *httptest.Server, sessionDir string) *DriveAdapter {
	t.Helper()
	client, err := NewClient("test@icloud.com", sessionDir, false)
	if err != nil {
		t.Fatal(err)
	}
	client.session.allowTestEndpoints = true
	client.session.httpClient = &http.Client{
		Transport:     srv.Client().Transport,
		CheckRedirect: client.session.checkRedirect,
	}
	client.session.noRedirHTTP = &http.Client{
		Transport: srv.Client().Transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	client.driveInitialized = true
	return &DriveAdapter{
		Client:           client,
		driveRoot:        srv.URL,
		documentRoot:     srv.URL,
		ScanWorkers:      2,
		ScanBatchSize:    4,
		BatchMaxChildren: defaultBatchMaxChild,
		nodeCache:        make(map[string]*DriveNode),
		uploadLocks:      make(map[string]*sync.Mutex),
	}
}
