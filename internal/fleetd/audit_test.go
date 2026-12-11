package fleetd

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/txsvc/fleetctl/internal/audit"
)

// auditEntry is one entry as GET /api/v1/audit answers it.
type auditEntry struct {
	ID         int64     `json:"id"`
	Time       time.Time `json:"time"`
	User       string    `json:"user"`
	Credential struct {
		Kind string `json:"kind"`
		ID   string `json:"id"`
	} `json:"credential"`
	Action    string `json:"action"`
	Resource  string `json:"resource"`
	RequestID string `json:"request_id"`
}

// auditPage is the answer of GET /api/v1/audit.
type auditPage struct {
	Items      []auditEntry `json:"items"`
	NextCursor *string      `json:"next_cursor"`
}

// listAudit asks GET /api/v1/audit with query and token, and fails the test
// unless it answers 200.
func (ts *testServer) listAudit(t *testing.T, token string, query url.Values) auditPage {
	t.Helper()
	u := ts.url + "/api/v1/audit"
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	status, raw := do(t, http.MethodGet, u, token, nil)
	if status != http.StatusOK {
		t.Fatalf("GET %s: status %d, want 200: %s", u, status, raw)
	}
	var page auditPage
	decode(t, raw, &page)
	return page
}

// auditEntries returns every entry the audit log lists, newest first.
func (ts *testServer) auditEntries(t *testing.T) []auditEntry {
	t.Helper()
	return ts.listAudit(t, ts.adminToken, url.Values{"limit": {"1000"}}).Items
}

// createAdminUser creates a user of an identity provider, makes it an admin,
// and returns its id.
func (ts *testServer) createAdminUser(t *testing.T, username string) string {
	t.Helper()
	status, raw := do(t, http.MethodPost, ts.url+"/api/v1/users", ts.adminToken, map[string]string{
		"username":    username,
		"email":       username + "@example.com",
		"provider":    "github",
		"provider_id": "id-" + username,
	})
	if status != http.StatusCreated {
		t.Fatalf("create user %s: status %d: %s", username, status, raw)
	}
	var user struct {
		ID string `json:"id"`
	}
	decode(t, raw, &user)
	status, raw = do(t, http.MethodPost, ts.url+"/api/v1/users/"+user.ID+"/promote", ts.adminToken, nil)
	if status != http.StatusOK {
		t.Fatalf("promote %s: status %d: %s", username, status, raw)
	}
	return user.ID
}

func TestChangeIsRecordedWithWhoMadeItAndTheRequestID(t *testing.T) {
	ts := newTestServer(t, func(s *Server) {
		s.APIGroup().POST("/test-things", func(c echo.Context) error {
			audit.Name(c, "thing.create", "things/a")
			return c.JSON(http.StatusCreated, map[string]string{"name": "a"})
		})
	})
	adminID := ts.createAdminUser(t, "operator")
	apiKey, keyID := ts.mustCreateAPIKeyWithID(t, adminID)
	before := len(ts.auditEntries(t))
	start := time.Now()

	requests := []struct {
		name  string
		token string
		path  string
		body  any
	}{
		{name: "admin token creates a user", token: ts.adminToken, path: "/api/v1/users",
			body: map[string]string{"username": "first", "email": "first@example.com"}},
		{name: "API key of an admin creates a user", token: apiKey, path: "/api/v1/users",
			body: map[string]string{"username": "second", "email": "second@example.com"}},
		{name: "handler that names its action", token: ts.adminToken, path: "/api/v1/test-things",
			body: map[string]string{"name": "a"}},
	}
	requestIDs := make([]string, len(requests))
	for i, req := range requests {
		status, header, raw := send(t, http.MethodPost, ts.url+req.path, req.token, req.body)
		if status != http.StatusCreated {
			t.Fatalf("%s: status %d, want 201: %s", req.name, status, raw)
		}
		requestIDs[i] = header.Get("X-Request-ID")
		if requestIDs[i] == "" {
			t.Fatalf("%s: answer has no X-Request-ID", req.name)
		}
	}
	end := time.Now()

	entries := ts.auditEntries(t)
	if got := len(entries) - before; got != len(requests) {
		t.Fatalf("%d new entries, want %d: %+v", got, len(requests), entries)
	}
	// Newest first: the last request's entry leads.
	made := []auditEntry{entries[2], entries[1], entries[0]}
	want := []struct {
		user, kind, credID, action, resource string
	}{
		{"admin-token", "admin_token", "", "POST /api/v1/users", "users"},
		{adminID, "api_key", keyID, "POST /api/v1/users", "users"},
		{"admin-token", "admin_token", "", "thing.create", "things/a"},
	}
	for i, w := range want {
		e := made[i]
		t.Run(requests[i].name, func(t *testing.T) {
			if e.User != w.user || e.Credential.Kind != w.kind || e.Credential.ID != w.credID {
				t.Errorf("user %q, credential %+v; want user %q, credential {%s %q}", e.User, e.Credential, w.user, w.kind, w.credID)
			}
			if e.Action != w.action || e.Resource != w.resource {
				t.Errorf("action %q, resource %q; want %q, %q", e.Action, e.Resource, w.action, w.resource)
			}
			if e.RequestID != requestIDs[i] {
				t.Errorf("request_id %q, want the answer's X-Request-ID %q", e.RequestID, requestIDs[i])
			}
			if e.ID <= 0 || e.Time.Before(start.Add(-time.Second)) || e.Time.After(end.Add(time.Second)) {
				t.Errorf("id %d, time %s; want an id and a time between %s and %s", e.ID, e.Time, start, end)
			}
		})
	}
}

func TestReadsRefusalsAndAnonymousRequestsAreNotRecorded(t *testing.T) {
	ok := func(c echo.Context) error { return c.NoContent(http.StatusOK) }
	ts := newTestServer(t, func(s *Server) {
		// Authenticated, and answering 2xx to methods that only read.
		s.APIGroup().HEAD("/test-read", ok)
		s.APIGroup().OPTIONS("/test-read", ok)
		// Outside apikit's API group, so it runs without authentication.
		s.Echo().POST("/api/v1/test-open", ok)
	})
	agentID := ts.createLocalUser(t, "agent")
	pat := ts.mustCreateToken(t, agentID, "devices:write")

	requests := []struct {
		name   string
		method string
		path   string
		token  string
		body   any
		status int
	}{
		{name: "GET as admin", method: http.MethodGet, path: "/api/v1/users", token: ts.adminToken, status: http.StatusOK},
		{name: "HEAD as admin", method: http.MethodHead, path: "/api/v1/test-read", token: ts.adminToken, status: http.StatusOK},
		{name: "OPTIONS as admin", method: http.MethodOptions, path: "/api/v1/test-read", token: ts.adminToken, status: http.StatusOK},
		{name: "invalid body as admin", method: http.MethodPost, path: "/api/v1/users", token: ts.adminToken,
			body: map[string]string{"email": "no-username@example.com"}, status: http.StatusBadRequest},
		{name: "token that may not", method: http.MethodPost, path: "/api/v1/users", token: pat,
			body: map[string]string{"username": "intruder", "email": "intruder@example.com"}, status: http.StatusForbidden},
		{name: "without a credential", method: http.MethodPost, path: "/api/v1/test-open",
			body: map[string]string{}, status: http.StatusOK},
	}
	for _, req := range requests {
		t.Run(req.name, func(t *testing.T) {
			before := len(ts.auditEntries(t))

			status, raw := do(t, req.method, ts.url+req.path, req.token, req.body)

			if status != req.status {
				t.Fatalf("status %d, want %d: %s", status, req.status, raw)
			}
			if after := len(ts.auditEntries(t)); after != before {
				t.Errorf("%d entries after the request, want %d", after, before)
			}
		})
	}
}

func TestAuditListPagesNewestFirst(t *testing.T) {
	ts := newTestServer(t)
	for i := 0; i < 250; i++ {
		if _, err := ts.srv.AuditLog().Record(context.Background(), audit.Entry{
			User:       "admin-token",
			Credential: audit.Credential{Kind: "admin_token"},
			Action:     "POST /api/v1/users",
			Resource:   "users",
			RequestID:  "req",
		}); err != nil {
			t.Fatalf("Record: %v", err)
		}
	}

	first := ts.listAudit(t, ts.adminToken, nil)
	if len(first.Items) != 100 {
		t.Fatalf("first page holds %d entries, want 100", len(first.Items))
	}
	for i := 1; i < len(first.Items); i++ {
		prev, cur := first.Items[i-1], first.Items[i]
		if cur.ID >= prev.ID || cur.Time.After(prev.Time) {
			t.Fatalf("entry %d (id %d, %s) follows id %d, %s: not newest first", i, cur.ID, cur.Time, prev.ID, prev.Time)
		}
	}

	seen := map[int64]bool{}
	total := 0
	page := first
	for pages := 1; ; pages++ {
		for _, e := range page.Items {
			seen[e.ID] = true
			total++
		}
		if page.NextCursor == nil {
			break
		}
		if pages > 10 {
			t.Fatal("next_cursor never ends")
		}
		page = ts.listAudit(t, ts.adminToken, url.Values{"cursor": {*page.NextCursor}})
	}
	if total != 250 || len(seen) != 250 {
		t.Errorf("the pages hold %d entries, %d distinct; want 250 and 250", total, len(seen))
	}

	all := ts.listAudit(t, ts.adminToken, url.Values{"limit": {"1000"}})
	if len(all.Items) != 250 || all.NextCursor != nil {
		t.Errorf("limit=1000 gave %d entries and next_cursor %v; want 250 and none", len(all.Items), all.NextCursor)
	}
}

func TestAuditListRefusesParametersItCannotUse(t *testing.T) {
	ts := newTestServer(t)
	tests := []struct {
		param, value string
	}{
		{"since", "yesterday"},
		{"limit", "0"},
		{"limit", "1001"},
		{"limit", "abc"},
		{"cursor", "garbage"},
	}
	for _, tt := range tests {
		t.Run(tt.param+"="+tt.value, func(t *testing.T) {
			u := ts.url + "/api/v1/audit?" + url.Values{tt.param: {tt.value}}.Encode()
			status, raw := do(t, http.MethodGet, u, ts.adminToken, nil)
			e := assertRefused(t, status, raw, http.StatusBadRequest, "invalid-request")
			if !strings.Contains(e.Error.Message, tt.param) {
				t.Errorf("message %q does not name %s", e.Error.Message, tt.param)
			}
		})
	}
}

func TestAuditListNeedsTheAuditReadPermission(t *testing.T) {
	ts := newTestServer(t)
	agentID := ts.createLocalUser(t, "agent")
	reader := ts.mustCreateToken(t, agentID, "devices:read")
	auditor := ts.mustCreateToken(t, agentID, "audit:read")
	before := len(ts.auditEntries(t))

	status, raw := do(t, http.MethodGet, ts.url+"/api/v1/audit", reader, nil)
	assertRefused(t, status, raw, http.StatusForbidden, "forbidden")

	ts.listAudit(t, auditor, nil)
	if after := len(ts.auditEntries(t)); after != before {
		t.Errorf("%d entries after the calls, want %d", after, before)
	}
}

func TestAuditEntrySurvivesRestart(t *testing.T) {
	ts := newTestServer(t)
	status, header, raw := send(t, http.MethodPost, ts.url+"/api/v1/users", ts.adminToken,
		map[string]string{"username": "kept", "email": "kept@example.com"})
	if status != http.StatusCreated {
		t.Fatalf("create user: status %d: %s", status, raw)
	}
	requestID := header.Get("X-Request-ID")

	ts.stop()
	restarted := startServer(t, ts.dbPath)
	restarted.adminToken = ts.adminToken

	entries := restarted.auditEntries(t)
	if len(entries) != 1 || entries[0].RequestID != requestID || entries[0].Resource != "users" {
		t.Errorf("entries after restart %+v, want the one of request %s", entries, requestID)
	}
}

func TestStartRemovesEntriesPastTheRetention(t *testing.T) {
	ts := newTestServer(t)
	past := func() time.Time { return time.Now().Add(-audit.Retention - time.Hour) }
	old, err := audit.NewStore(ts.srv.DB().SqlDB, past)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	if _, err := old.Record(context.Background(), audit.Entry{User: "admin-token", Action: "old", Resource: "users"}); err != nil {
		t.Fatalf("Record: %v", err)
	}

	ts.stop()
	restarted := startServer(t, ts.dbPath)

	deadline := time.Now().Add(5 * time.Second)
	for {
		var rows int
		if err := restarted.srv.DB().SqlDB.QueryRow(`SELECT COUNT(*) FROM audit_entries`).Scan(&rows); err != nil {
			t.Fatalf("count rows: %v", err)
		}
		if rows == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d entries past the retention remain 5s after the start", rows)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestFailedAuditWriteKeepsTheAnswerAndIsCounted(t *testing.T) {
	ts := newTestServer(t)
	if _, err := ts.srv.DB().SqlDB.Exec(`DROP TABLE audit_entries`); err != nil {
		t.Fatalf("drop the audit table: %v", err)
	}

	status, raw := do(t, http.MethodPost, ts.url+"/api/v1/users", ts.adminToken,
		map[string]string{"username": "unrecorded", "email": "unrecorded@example.com"})

	if status != http.StatusCreated {
		t.Errorf("status %d, want 201: %s", status, raw)
	}
	if n := ts.srv.AuditWriteFailures(); n != 1 {
		t.Errorf("%d write failures counted, want 1", n)
	}
}

func TestPurgerRemovesEntriesThatPassTheRetentionWithoutARestart(t *testing.T) {
	ts := newTestServer(t)
	var now atomic.Int64
	now.Store(time.Now().UnixNano())
	store, err := audit.NewStore(ts.srv.DB().SqlDB, func() time.Time { return time.Unix(0, now.Load()) })
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	if _, err := store.Record(context.Background(), audit.Entry{User: "admin-token", Action: "aging", Resource: "users"}); err != nil {
		t.Fatalf("Record: %v", err)
	}
	aging := func() int {
		t.Helper()
		var rows int
		if err := ts.srv.DB().SqlDB.QueryRow(`SELECT COUNT(*) FROM audit_entries WHERE action = 'aging'`).Scan(&rows); err != nil {
			t.Fatalf("count rows: %v", err)
		}
		return rows
	}

	p := newPurger(store, 10*time.Millisecond)
	p.run()
	t.Cleanup(p.halt)

	// The removal at the start and the next few leave a young entry alone.
	time.Sleep(100 * time.Millisecond)
	if rows := aging(); rows != 1 {
		t.Fatalf("%d entries before the retention passed, want 1", rows)
	}

	now.Add(int64(audit.Retention + time.Hour))
	deadline := time.Now().Add(5 * time.Second)
	for aging() != 0 {
		if time.Now().After(deadline) {
			t.Fatal("the entry past the retention remains 5s later: the removal did not repeat")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
