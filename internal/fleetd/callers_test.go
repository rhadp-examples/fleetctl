package fleetd

import (
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/txsvc/apikit"
)

// assertRefused asserts that the answer is the error envelope with status
// want and error type wantType.
func assertRefused(t *testing.T, status int, raw []byte, want int, wantType string) errorBody {
	t.Helper()
	if status != want {
		t.Fatalf("status %d, want %d: %s", status, want, raw)
	}
	var e errorBody
	decode(t, raw, &e)
	if e.Error.Code != want || e.Error.Message == "" || e.Error.ErrorType != wantType {
		t.Errorf("error %+v, want code %d, a message and error_type %s", e.Error, want, wantType)
	}
	return e
}

func TestTokenWithoutThePermissionIsRefusedAndChangesNothing(t *testing.T) {
	// A route guarded as fleet resources are: it changes state only after the
	// permission check passed.
	var changes atomic.Int64
	ts := newTestServer(t, func(s *Server) {
		s.APIGroup().POST("/test-devices", func(c echo.Context) error {
			if err := apikit.RequirePermission(c, "devices", "write"); err != nil {
				return err
			}
			changes.Add(1)
			return c.JSON(http.StatusCreated, map[string]string{"status": "created"})
		})
	})
	userID := ts.createLocalUser(t, "agent")
	reader := ts.mustCreateToken(t, userID, "devices:read")
	writer := ts.mustCreateToken(t, userID, "devices:write")

	status, raw := do(t, http.MethodPost, ts.url+"/api/v1/test-devices", reader, map[string]string{})
	assertRefused(t, status, raw, http.StatusForbidden, "forbidden")
	if n := changes.Load(); n != 0 {
		t.Fatalf("the refused request changed state %d times", n)
	}

	status, raw = do(t, http.MethodPost, ts.url+"/api/v1/test-devices", writer, map[string]string{})
	if status != http.StatusCreated {
		t.Fatalf("token with devices:write: status %d, want 201: %s", status, raw)
	}
	if n := changes.Load(); n != 1 {
		t.Errorf("the permitted request changed state %d times, want 1", n)
	}
}

func TestCredentialThatIsNotAdminCannotCreateUsersOrTokens(t *testing.T) {
	ts := newTestServer(t)
	agentID := ts.createLocalUser(t, "agent")
	other := ts.createLocalUser(t, "other")
	everything := make([]string, 0, len(Permissions()))
	for _, p := range Permissions() {
		everything = append(everything, p.Resource+":"+p.Action)
	}
	pat := ts.mustCreateToken(t, agentID, everything...)
	operatorID := ts.createLocalUser(t, "operator")
	apiKey := ts.mustCreateAPIKey(t, operatorID)

	credentials := []struct {
		name  string
		token string
	}{
		{name: "token with every permission", token: pat},
		{name: "API key of a user who is not an admin", token: apiKey},
	}
	requests := []struct {
		name string
		path string
		body any
	}{
		{name: "create a user", path: "/api/v1/users",
			body: map[string]string{"username": "intruder", "email": "intruder@example.com"}},
		{name: "create a token for another user", path: "/api/v1/users/" + other + "/tokens",
			body: map[string]any{"name": "stolen", "permissions": []string{"devices:read"}}},
	}
	for _, cred := range credentials {
		for _, req := range requests {
			t.Run(cred.name+"/"+req.name, func(t *testing.T) {
				users, tokens := ts.userCount(t), ts.tokenCount(t, other)

				status, raw := do(t, http.MethodPost, ts.url+req.path, cred.token, req.body)

				assertRefused(t, status, raw, http.StatusForbidden, "forbidden")
				if n := ts.userCount(t); n != users {
					t.Errorf("user count %d after the refusal, want %d", n, users)
				}
				if n := ts.tokenCount(t, other); n != tokens {
					t.Errorf("token count of the other user %d after the refusal, want %d", n, tokens)
				}
			})
		}
	}
}

func TestTokenForUserOfAnIdentityProviderIsRefused(t *testing.T) {
	ts := newTestServer(t)
	status, raw := do(t, http.MethodPost, ts.url+"/api/v1/users", ts.adminToken, map[string]string{
		"username":    "octocat",
		"email":       "octocat@example.com",
		"provider":    "github",
		"provider_id": "583231",
	})
	if status != http.StatusCreated {
		t.Fatalf("create user with a provider: status %d: %s", status, raw)
	}
	var user struct {
		ID string `json:"id"`
	}
	decode(t, raw, &user)

	status, raw = ts.createToken(t, user.ID, "devices:read")

	e := assertRefused(t, status, raw, http.StatusConflict, "conflict")
	if want := "tokens can be created only for local users"; e.Error.Message != want {
		t.Errorf("message %q, want %q", e.Error.Message, want)
	}
	if n := ts.tokenCount(t, user.ID); n != 0 {
		t.Errorf("the user holds %d tokens after the refusal, want 0", n)
	}
}

func TestRequestWithoutAValidCredentialIsUnauthenticated(t *testing.T) {
	writeTestCA(t)
	ts := newTestServer(t)
	userID := ts.createLocalUser(t, "agent")
	expired := ts.mustCreateToken(t, userID, "devices:read")
	if status, raw := do(t, http.MethodGet, ts.url+"/api/v1/ca", expired, nil); status != http.StatusOK {
		t.Fatalf("token before its expiry: status %d, want 200: %s", status, raw)
	}
	past := time.Now().Add(-time.Hour).UTC().Format("2006-01-02T15:04:05Z")
	if _, err := ts.srv.DB().SqlDB.Exec(`UPDATE pats SET expires_at = ? WHERE user_id = ?`, past, userID); err != nil {
		t.Fatalf("move the token's expiry into the past: %v", err)
	}

	tests := []struct {
		name  string
		token string
	}{
		{name: "no header"},
		{name: "unknown credential", token: "nonsense"},
		{name: "token past its expiry", token: expired},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			status, raw := do(t, http.MethodGet, ts.url+"/api/v1/ca", tt.token, nil)
			assertRefused(t, status, raw, http.StatusUnauthorized, "unauthenticated")
		})
	}
}
