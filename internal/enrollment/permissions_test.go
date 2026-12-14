package enrollment_test

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	"github.com/rhadp/fleetctl/internal/audit"
	"github.com/rhadp/fleetctl/internal/fleetd"
	"github.com/rhadp/fleetctl/internal/fleetd/fleetdtest"
)

// everyPermissionBut returns every permission the fleet service registers,
// each "resource:action", except except.
func everyPermissionBut(except string) []string {
	var perms []string
	for _, p := range fleetd.Permissions() {
		if name := p.Resource + ":" + p.Action; name != except {
			perms = append(perms, name)
		}
	}
	return perms
}

// auditEntries returns every entry of the fleet service's audit log, oldest
// first.
func auditEntries(t *testing.T, svc *fleetdtest.Service) []audit.Entry {
	t.Helper()
	page, err := svc.Server.AuditLog().List(context.Background(), audit.Filter{Limit: audit.MaxLimit})
	if err != nil {
		t.Fatalf("list audit entries: %v", err)
	}
	if page.NextCursor != "" {
		t.Fatalf("more than %d audit entries", audit.MaxLimit)
	}
	// The audit log lists the newest entry first.
	entries := make([]audit.Entry, 0, len(page.Items))
	for i := len(page.Items) - 1; i >= 0; i-- {
		entries = append(entries, page.Items[i])
	}
	return entries
}

// logCapture holds what the fleet service logs while a test runs; the
// server's goroutines write to it as the test reads it.
type logCapture struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

// Write adds p to the captured log.
func (l *logCapture) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

// String returns everything logged so far.
func (l *logCapture) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// captureLog sends the log, at level info and above, to a capture until the
// test ends, and returns the capture.
func captureLog(t *testing.T) *logCapture {
	t.Helper()
	capture := &logCapture{}
	out, level := logrus.StandardLogger().Out, logrus.GetLevel()
	logrus.SetOutput(capture)
	logrus.SetLevel(logrus.InfoLevel)
	t.Cleanup(func() {
		logrus.SetOutput(out)
		logrus.SetLevel(level)
	})
	return capture
}

// assertHoldsNoPlaintext fails the test when text holds any of the token
// plaintexts.
func assertHoldsNoPlaintext(t *testing.T, what, text string, plaintexts []string) {
	t.Helper()
	for _, p := range plaintexts {
		if strings.Contains(text, p) {
			t.Errorf("%s holds the plaintext of a token: %s", what, text)
		}
	}
}

func TestEnrollmentRequestsWithoutTheNeededPermissionAreRefusedAndChangeNothing(t *testing.T) {
	approveDID, denyDID, reopenDID := didOf(1), didOf(2), didOf(3)
	svc, _ := pendingWithCA(t, nil, approveDID, denyDID, reopenDID)
	mustDecide(t, svc, reopenDID, "deny", map[string]any{"reason": "unknown serial"})
	revoked := createToken(t, svc, "")

	endpoints := []struct {
		name   string
		method string
		path   string
		body   any
		needs  string
	}{
		{"create tokens", http.MethodPost, "/api/v1/enrollment-tokens", map[string]any{"count": 2}, "enrollments:write"},
		{"list tokens", http.MethodGet, "/api/v1/enrollment-tokens", nil, "enrollments:read"},
		{"revoke a token", http.MethodDelete, "/api/v1/enrollment-tokens/" + revoked.ID, nil, "enrollments:write"},
		{"list enrollment requests", http.MethodGet, "/api/v1/enrollments", nil, "enrollments:read"},
		{"approve a request", http.MethodPost, "/api/v1/enrollments/" + approveDID + "/approve", map[string]any{"labels": map[string]string{"region": "eu"}}, "enrollments:write"},
		{"deny a request", http.MethodPost, "/api/v1/enrollments/" + denyDID + "/deny", map[string]any{"reason": "not ours"}, "enrollments:write"},
		{"reopen a request", http.MethodPost, "/api/v1/enrollments/" + reopenDID + "/reopen", nil, "enrollments:write"},
	}

	userID := svc.CreateLocalUser(t, "agent")
	without := map[string]string{}
	only := map[string]string{}
	for _, ep := range endpoints {
		if _, ok := without[ep.needs]; !ok {
			without[ep.needs] = svc.CreateToken(t, userID, everyPermissionBut(ep.needs)...)
			only[ep.needs] = svc.CreateToken(t, userID, ep.needs)
		}
	}

	for _, ep := range endpoints {
		t.Run("without "+ep.needs+": "+ep.name, func(t *testing.T) {
			tokens, requests := listTokens(t, svc, "?limit=1000"), listEnrollments(t, svc, "limit=1000")
			devices, entries := deviceCount(t, svc), auditEntryCount(t, svc)

			status, raw := svc.Do(t, ep.method, ep.path, without[ep.needs], ep.body)
			assertRefused(t, status, raw, http.StatusForbidden, "forbidden")

			if after := listTokens(t, svc, "?limit=1000"); string(after) != string(tokens) {
				t.Errorf("tokens after the refusal:\n%s\nwant:\n%s", after, tokens)
			}
			if after := listEnrollments(t, svc, "limit=1000"); !sameRequests(after, requests) {
				t.Errorf("enrollment requests after the refusal: %+v, want %+v", after.Items, requests.Items)
			}
			if n := deviceCount(t, svc); n != devices {
				t.Errorf("%d devices after the refusal, want %d", n, devices)
			}
			if n := auditEntryCount(t, svc); n != entries {
				t.Errorf("%d audit entries after the refusal, want %d", n, entries)
			}
		})
	}

	for _, ep := range endpoints {
		t.Run("with only "+ep.needs+": "+ep.name, func(t *testing.T) {
			status, raw := svc.Do(t, ep.method, ep.path, only[ep.needs], ep.body)
			if status == http.StatusForbidden || status < 200 || status > 299 {
				t.Errorf("status %d, want 2xx: %s", status, raw)
			}
		})
	}
}

// sameRequests reports whether two pages of enrollment requests list the same
// requests in the same states.
func sameRequests(a, b enrollmentPage) bool {
	if len(a.Items) != len(b.Items) {
		return false
	}
	for i := range a.Items {
		x, y := a.Items[i], b.Items[i]
		if x.DID != y.DID || x.State != y.State || (x.Reason == nil) != (y.Reason == nil) ||
			(x.Reason != nil && *x.Reason != *y.Reason) || (x.DecidedAt == nil) != (y.DecidedAt == nil) {
			return false
		}
	}
	return true
}

func TestEnrollmentChangesAreAuditedUnderTheirResourceWithoutAPlaintext(t *testing.T) {
	svc, _ := pendingWithCA(t, nil)
	approveDID, denyDID := didOf(1), didOf(2)
	var plaintexts []string
	for _, did := range []string{approveDID, denyDID} {
		tok := createToken(t, svc, "")
		plaintexts = append(plaintexts, tok.Token)
		mustEnroll(t, svc, enrollBody(t, tok.Token, did, newDeviceKey(t)))
	}
	setup := len(auditEntries(t, svc))
	log := captureLog(t)

	one := createToken(t, svc, "")
	several := createTokens(t, svc, map[string]any{"count": 3})
	plaintexts = append(plaintexts, one.Token)
	for _, tok := range several {
		plaintexts = append(plaintexts, tok.Token)
	}
	if status, raw := revokeToken(t, svc, several[0].ID); status != http.StatusNoContent {
		t.Fatalf("revoke %s: status %d, want 204: %s", several[0].ID, status, raw)
	}
	mustDecide(t, svc, approveDID, "approve", map[string]any{"labels": map[string]string{"region": "eu"}})
	mustDecide(t, svc, denyDID, "deny", map[string]any{"reason": "unknown serial"})
	mustDecide(t, svc, denyDID, "reopen", nil)

	want := []string{
		"enrollment-token.create enrollment-tokens/" + one.ID,
		"enrollment-token.create enrollment-tokens",
		"enrollment-token.revoke enrollment-tokens/" + several[0].ID,
		"enrollment.approve enrollments/" + approveDID,
		"enrollment.deny enrollments/" + denyDID,
		"enrollment.reopen enrollments/" + denyDID,
	}
	var got []string
	for _, e := range auditEntries(t, svc)[setup:] {
		got = append(got, e.Action+" "+e.Resource)
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("audit entries of the changes, oldest first:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	// The entries are listed by GET /audit, which never holds a plaintext.
	status, raw := svc.Do(t, http.MethodGet, "/api/v1/audit?limit=1000", svc.AdminToken, nil)
	if status != http.StatusOK {
		t.Fatalf("list audit: status %d, want 200: %s", status, raw)
	}
	var page audit.Page
	fleetdtest.Decode(t, raw, &page)
	listed := map[string]bool{}
	for _, e := range page.Items {
		listed[e.Action+" "+e.Resource] = true
	}
	for _, w := range want {
		if !listed[w] {
			t.Errorf("GET /audit does not list the entry %q", w)
		}
	}
	assertHoldsNoPlaintext(t, "the audit list", string(raw), plaintexts)

	// A refusal of a token, used or revoked, does not echo it either.
	for _, plaintext := range []string{plaintexts[0], several[0].Token} {
		status, raw := postEnroll(t, svc, enrollBody(t, plaintext, didOf(9), newDeviceKey(t)))
		assertRefused(t, status, raw, http.StatusUnauthorized, "invalid-enrollment-token")
		assertHoldsNoPlaintext(t, "the refusal", string(raw), plaintexts)
	}

	logged := log.String()
	if !strings.Contains(logged, "/api/v1/enrollment-tokens") {
		t.Errorf("the log holds no request of the test: %s", logged)
	}
	assertHoldsNoPlaintext(t, "the log", logged, plaintexts)
}

func TestDeviceRequestsRecordNoAuditEntry(t *testing.T) {
	did := didOf(1)
	svc, _ := pendingWithCA(t, nil)
	tok := createToken(t, svc, "")
	key := newDeviceKey(t)
	entries := auditEntryCount(t, svc)

	mustEnroll(t, svc, enrollBody(t, tok.Token, did, key))
	status, raw := postEnroll(t, svc, enrollBody(t, tok.Token, didOf(2), newDeviceKey(t)))
	assertRefused(t, status, raw, http.StatusUnauthorized, "invalid-enrollment-token")

	if status, raw := getOutcome(t, svc, did, signedHeaders(t, key, did, time.Now())); status != http.StatusOK {
		t.Errorf("signed outcome: status %d, want 200: %s", status, raw)
	}
	if status, raw := getOutcome(t, svc, did, nil); status != http.StatusUnauthorized {
		t.Errorf("unsigned outcome: status %d, want 401: %s", status, raw)
	}
	if status, raw := getOutcome(t, svc, didOf(3), signedHeaders(t, key, didOf(3), time.Now())); status != http.StatusUnauthorized {
		t.Errorf("outcome of an unknown DID: status %d, want 401: %s", status, raw)
	}

	if n := auditEntryCount(t, svc); n != entries {
		t.Errorf("%d audit entries after the device's requests, want %d", n, entries)
	}
}
