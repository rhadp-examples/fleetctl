package enrollment_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rhadp/fleetctl/internal/enrollment"
	"github.com/rhadp/fleetctl/internal/fleetd/fleetdtest"
)

// testClock is a clock a test sets and moves.
type testClock struct {
	mu  sync.Mutex
	now time.Time
}

// newTestClock returns a clock that stands at the current second until a
// test moves it.
func newTestClock() *testClock {
	return &testClock{now: time.Now().UTC().Truncate(time.Second)}
}

// Now is the time the clock stands at.
func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// Advance moves the clock d forward.
func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// issuedToken is an enrollment token as its creation answers it.
type issuedToken struct {
	ID        string `json:"id"`
	Token     string `json:"token"`
	ExpiresAt string `json:"expires_at"`
	CreatedAt string `json:"created_at"`
}

// listedToken is an enrollment token as the list answers it.
type listedToken struct {
	ID        string  `json:"id"`
	State     string  `json:"state"`
	ExpiresAt string  `json:"expires_at"`
	CreatedAt string  `json:"created_at"`
	UsedBy    *string `json:"used_by"`
}

// tokenPage is a page of the list of enrollment tokens.
type tokenPage struct {
	Items      []listedToken `json:"items"`
	NextCursor string        `json:"next_cursor"`
}

// startWithClock starts the fleet service on a fresh database with clock as
// the clock of its enrollment.
func startWithClock(t *testing.T, clock *testClock) *fleetdtest.Service {
	t.Helper()
	return fleetdtest.StartWith(t, fleetdtest.Config{Now: clock.Now})
}

// createTokens posts body to the token collection, fails the test unless the
// fleet service answers 201, and returns the tokens it answered.
func createTokens(t *testing.T, svc *fleetdtest.Service, body any) []issuedToken {
	t.Helper()
	status, raw := svc.Do(t, http.MethodPost, "/api/v1/enrollment-tokens", svc.AdminToken, body)
	if status != http.StatusCreated {
		t.Fatalf("create tokens with %v: status %d, want 201: %s", body, status, raw)
	}
	var answer struct {
		Items []issuedToken `json:"items"`
	}
	fleetdtest.Decode(t, raw, &answer)
	return answer.Items
}

// createToken creates one token with ttl, the default when empty, and
// returns it.
func createToken(t *testing.T, svc *fleetdtest.Service, ttl string) issuedToken {
	t.Helper()
	body := map[string]any{}
	if ttl != "" {
		body["ttl"] = ttl
	}
	tokens := createTokens(t, svc, body)
	if len(tokens) != 1 {
		t.Fatalf("created %d tokens, want 1", len(tokens))
	}
	return tokens[0]
}

// listTokens returns the raw answer of GET /enrollment-tokens with query,
// and fails the test unless the fleet service answers 200.
func listTokens(t *testing.T, svc *fleetdtest.Service, query string) []byte {
	t.Helper()
	status, raw := svc.Do(t, http.MethodGet, "/api/v1/enrollment-tokens"+query, svc.AdminToken, nil)
	if status != http.StatusOK {
		t.Fatalf("list tokens%s: status %d, want 200: %s", query, status, raw)
	}
	return raw
}

// allTokens returns every listed token, newest first.
func allTokens(t *testing.T, svc *fleetdtest.Service) []listedToken {
	t.Helper()
	var page tokenPage
	fleetdtest.Decode(t, listTokens(t, svc, "?limit=1000"), &page)
	return page.Items
}

// tokenState returns the listed state of the token id, and fails the test
// when the list does not have it.
func tokenState(t *testing.T, svc *fleetdtest.Service, id string) listedToken {
	t.Helper()
	for _, tok := range allTokens(t, svc) {
		if tok.ID == id {
			return tok
		}
	}
	t.Fatalf("token %s is not listed", id)
	return listedToken{}
}

// useToken has the fleet service's enrollment use plaintext for did, as an
// enrollment request does, and returns its error.
func useToken(t *testing.T, svc *fleetdtest.Service, plaintext, did string) error {
	t.Helper()
	ctx := context.Background()
	return svc.Server.DB().WithTx(ctx, func(tx *sql.Tx) error {
		_, err := svc.Server.Enrollment().UseToken(ctx, tx, plaintext, did)
		return err
	})
}

// revokeToken sends DELETE for the token id and returns the answer.
func revokeToken(t *testing.T, svc *fleetdtest.Service, id string) (int, []byte) {
	t.Helper()
	return svc.Do(t, http.MethodDelete, "/api/v1/enrollment-tokens/"+id, svc.AdminToken, nil)
}

// mustParseTime parses an RFC 3339 time the fleet service answered.
func mustParseTime(t *testing.T, field, value string) time.Time {
	t.Helper()
	at, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		t.Fatalf("%s %q is not an RFC 3339 time: %v", field, value, err)
	}
	return at
}

// assertExpiresIn fails the test unless tok expires ttl after now, within a
// minute.
func assertExpiresIn(t *testing.T, tok issuedToken, now time.Time, ttl time.Duration) {
	t.Helper()
	expires := mustParseTime(t, "expires_at", tok.ExpiresAt)
	if d := expires.Sub(now.Add(ttl)); d < -time.Minute || d > time.Minute {
		t.Errorf("token %s expires at %s, want %s within a minute", tok.ID, expires, now.Add(ttl))
	}
	mustParseTime(t, "created_at", tok.CreatedAt)
}

func TestCreateTokensAnswersEachPlaintextWithDefaultsAndAtTheLimits(t *testing.T) {
	clock := newTestClock()
	svc := startWithClock(t, clock)

	one := createTokens(t, svc, map[string]any{})
	if len(one) != 1 {
		t.Fatalf("created %d tokens with no count, want 1", len(one))
	}
	if one[0].ID == "" || one[0].Token == "" {
		t.Errorf("token %+v has no id or no plaintext", one[0])
	}
	assertExpiresIn(t, one[0], clock.Now(), 24*time.Hour)

	shortest := createTokens(t, svc, map[string]any{"ttl": "1m"})
	if len(shortest) != 1 {
		t.Fatalf("created %d tokens with ttl 1m, want 1", len(shortest))
	}
	assertExpiresIn(t, shortest[0], clock.Now(), time.Minute)

	most := createTokens(t, svc, map[string]any{"count": 100, "ttl": "7d"})
	if len(most) != 100 {
		t.Fatalf("created %d tokens with count 100, want 100", len(most))
	}
	plaintexts := map[string]bool{one[0].Token: true, shortest[0].Token: true}
	ids := map[string]bool{one[0].ID: true, shortest[0].ID: true}
	for _, tok := range most {
		assertExpiresIn(t, tok, clock.Now(), 7*24*time.Hour)
		if plaintexts[tok.Token] {
			t.Errorf("plaintext %q answered twice", tok.Token)
		}
		if ids[tok.ID] {
			t.Errorf("id %q answered twice", tok.ID)
		}
		plaintexts[tok.Token] = true
		ids[tok.ID] = true
	}
	if n := len(allTokens(t, svc)); n != 102 {
		t.Errorf("%d tokens listed, want 102", n)
	}
}

func TestCreateTokensRefusesAnInvalidCountOrTTLAndCreatesNone(t *testing.T) {
	svc := fleetdtest.Start(t)
	createToken(t, svc, "")

	cases := []struct {
		name  string
		body  string
		field string
	}{
		{"count 0", `{"count": 0}`, "count"},
		{"count 101", `{"count": 101}`, "count"},
		{"count a string", `{"count": "x"}`, "count"},
		{"count a fraction", `{"count": 1.5}`, "count"},
		{"ttl 0s", `{"ttl": "0s"}`, "ttl"},
		{"ttl under a minute", `{"ttl": "59s"}`, "ttl"},
		{"ttl 8d", `{"ttl": "8d"}`, "ttl"},
		{"ttl past 7 days", `{"ttl": "169h"}`, "ttl"},
		{"ttl soon", `{"ttl": "soon"}`, "ttl"},
		{"ttl a number", `{"ttl": 3600}`, "ttl"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, raw := svc.Do(t, http.MethodPost, "/api/v1/enrollment-tokens", svc.AdminToken, []byte(tc.body))
			if status != http.StatusBadRequest {
				t.Fatalf("status %d, want 400: %s", status, raw)
			}
			e := fleetdtest.DecodeError(t, raw)
			if e.Error.ErrorType != "invalid-request" {
				t.Errorf("error_type %q, want invalid-request", e.Error.ErrorType)
			}
			if !strings.Contains(e.Error.Message, tc.field) {
				t.Errorf("message %q does not name %s", e.Error.Message, tc.field)
			}
			if n := len(allTokens(t, svc)); n != 1 {
				t.Errorf("%d tokens listed after the refusal, want 1", n)
			}
		})
	}
}

func TestListTokensNewestFirstWithTheirStatesAndNeverAPlaintext(t *testing.T) {
	clock := newTestClock()
	svc := startWithClock(t, clock)

	expiring := createToken(t, svc, "1h")
	clock.Advance(time.Second)
	used := createToken(t, svc, "")
	clock.Advance(time.Second)
	revoked := createToken(t, svc, "")
	clock.Advance(time.Second)
	unused := createToken(t, svc, "")

	did := fmt.Sprintf("%032x", 7)
	if err := useToken(t, svc, used.Token, did); err != nil {
		t.Fatalf("use token: %v", err)
	}
	if status, raw := revokeToken(t, svc, revoked.ID); status != http.StatusNoContent {
		t.Fatalf("revoke: status %d, want 204: %s", status, raw)
	}
	clock.Advance(time.Hour)

	raw := listTokens(t, svc, "")
	for _, tok := range []issuedToken{expiring, used, revoked, unused} {
		if bytes.Contains(raw, []byte(tok.Token)) {
			t.Errorf("the list holds the plaintext of token %s", tok.ID)
		}
	}
	var items struct {
		Items []map[string]any `json:"items"`
	}
	fleetdtest.Decode(t, raw, &items)
	for _, item := range items.Items {
		if _, ok := item["token"]; ok {
			t.Errorf("listed item %v has a token field", item)
		}
	}

	want := []struct {
		id     string
		state  string
		usedBy *string
	}{
		{unused.ID, "unused", nil},
		{revoked.ID, "revoked", nil},
		{used.ID, "used", &did},
		{expiring.ID, "expired", nil},
	}
	var page tokenPage
	fleetdtest.Decode(t, raw, &page)
	if len(page.Items) != len(want) {
		t.Fatalf("listed %d tokens, want %d: %s", len(page.Items), len(want), raw)
	}
	for i, w := range want {
		got := page.Items[i]
		if got.ID != w.id || got.State != w.state {
			t.Errorf("item %d is %s %s, want %s %s", i, got.ID, got.State, w.id, w.state)
		}
		switch {
		case w.usedBy == nil && got.UsedBy != nil:
			t.Errorf("token %s used_by %q, want null", got.ID, *got.UsedBy)
		case w.usedBy != nil && (got.UsedBy == nil || *got.UsedBy != *w.usedBy):
			t.Errorf("token %s used_by %v, want %q", got.ID, got.UsedBy, *w.usedBy)
		}
		mustParseTime(t, "expires_at", got.ExpiresAt)
		mustParseTime(t, "created_at", got.CreatedAt)
	}

	var first, second tokenPage
	fleetdtest.Decode(t, listTokens(t, svc, "?limit=2"), &first)
	if len(first.Items) != 2 || first.NextCursor == "" {
		t.Fatalf("first page of 2: %d items, next_cursor %q", len(first.Items), first.NextCursor)
	}
	fleetdtest.Decode(t, listTokens(t, svc, "?limit=2&cursor="+first.NextCursor), &second)
	if len(second.Items) != 2 || second.NextCursor != "" {
		t.Fatalf("second page of 2: %d items, next_cursor %q", len(second.Items), second.NextCursor)
	}
	if got := []string{first.Items[0].ID, first.Items[1].ID, second.Items[0].ID, second.Items[1].ID}; got[0] != unused.ID ||
		got[1] != revoked.ID || got[2] != used.ID || got[3] != expiring.ID {
		t.Errorf("paged order %v, want %v", got, []string{unused.ID, revoked.ID, used.ID, expiring.ID})
	}

	// A used or revoked token keeps its state once its expiry has passed.
	clock.Advance(48 * time.Hour)
	if got := tokenState(t, svc, used.ID); got.State != "used" {
		t.Errorf("used token past its expiry is %s, want used", got.State)
	}
	if got := tokenState(t, svc, revoked.ID); got.State != "revoked" {
		t.Errorf("revoked token past its expiry is %s, want revoked", got.State)
	}
	if got := tokenState(t, svc, unused.ID); got.State != "expired" {
		t.Errorf("unused token past its expiry is %s, want expired", got.State)
	}
}

func TestRevokedTokenAdmitsNoEnrollmentRequest(t *testing.T) {
	svc := fleetdtest.Start(t)
	tok := createToken(t, svc, "")
	other := createToken(t, svc, "")

	status, raw := revokeToken(t, svc, tok.ID)
	if status != http.StatusNoContent {
		t.Fatalf("revoke: status %d, want 204: %s", status, raw)
	}
	if len(raw) != 0 {
		t.Errorf("revoke answered a body: %s", raw)
	}
	if got := tokenState(t, svc, tok.ID); got.State != "revoked" {
		t.Errorf("revoked token is listed %s, want revoked", got.State)
	}
	if err := useToken(t, svc, tok.Token, fmt.Sprintf("%032x", 1)); !errors.Is(err, enrollment.ErrInvalidToken) {
		t.Errorf("using a revoked token: %v, want ErrInvalidToken", err)
	}
	if err := useToken(t, svc, other.Token, fmt.Sprintf("%032x", 2)); err != nil {
		t.Errorf("using an unused token: %v, want it accepted", err)
	}
}

func TestRevokeRefusesUnknownUsedRevokedAndExpiredTokensAndChangesNothing(t *testing.T) {
	clock := newTestClock()
	svc := startWithClock(t, clock)

	used := createToken(t, svc, "")
	did := fmt.Sprintf("%032x", 3)
	if err := useToken(t, svc, used.Token, did); err != nil {
		t.Fatalf("use token: %v", err)
	}
	revoked := createToken(t, svc, "")
	if status, raw := revokeToken(t, svc, revoked.ID); status != http.StatusNoContent {
		t.Fatalf("revoke: status %d, want 204: %s", status, raw)
	}
	expired := createToken(t, svc, "1m")
	clock.Advance(2 * time.Minute)

	cases := []struct {
		name      string
		id        string
		status    int
		errorType string
		state     string
	}{
		{"unknown id", "no-such-token", http.StatusNotFound, "unknown-enrollment-token", ""},
		{"used", used.ID, http.StatusConflict, "wrong-state", "used"},
		{"revoked", revoked.ID, http.StatusConflict, "wrong-state", "revoked"},
		{"expired", expired.ID, http.StatusConflict, "wrong-state", "expired"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := allTokens(t, svc)
			status, raw := revokeToken(t, svc, tc.id)
			if status != tc.status {
				t.Fatalf("status %d, want %d: %s", status, tc.status, raw)
			}
			e := fleetdtest.DecodeError(t, raw)
			if e.Error.ErrorType != tc.errorType {
				t.Errorf("error_type %q, want %s", e.Error.ErrorType, tc.errorType)
			}
			if tc.state != "" && !strings.Contains(e.Error.Message, tc.state) {
				t.Errorf("message %q does not name the state %s", e.Error.Message, tc.state)
			}
			after := allTokens(t, svc)
			if !reflect.DeepEqual(after, before) {
				t.Errorf("tokens changed by the refusal:\nbefore %+v\nafter  %+v", before, after)
			}
		})
	}
	if got := tokenState(t, svc, used.ID); got.UsedBy == nil || *got.UsedBy != did {
		t.Errorf("used token used_by %v, want %q", got.UsedBy, did)
	}
}

func TestTokensAreKeptOnlyAsAOneWayHash(t *testing.T) {
	svc := fleetdtest.Start(t)
	tok := createToken(t, svc, "")
	svc.Stop(t)

	files, err := filepath.Glob(filepath.Join(svc.Dir, "fleetd.db*"))
	if err != nil || len(files) == 0 {
		t.Fatalf("database files in %s: %v, %v", svc.Dir, files, err)
	}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		if bytes.Contains(raw, []byte(tok.Token)) {
			t.Errorf("%s holds the plaintext of the token", filepath.Base(f))
		}
	}

	again := fleetdtest.StartWith(t, fleetdtest.Config{Dir: svc.Dir, AdminToken: svc.AdminToken})
	if got := tokenState(t, again, tok.ID); got.State != "unused" {
		t.Errorf("token after the restart is %s, want unused", got.State)
	}
	if err := useToken(t, again, tok.Token, fmt.Sprintf("%032x", 4)); err != nil {
		t.Errorf("using the token after the restart: %v, want it accepted", err)
	}
}
