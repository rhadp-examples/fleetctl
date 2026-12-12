package fleetd

import (
	"net/http"
	"slices"
	"strings"
	"testing"
)

var fleetPermissions = []string{
	"device_types:read", "device_types:write",
	"fleets:read", "fleets:write",
	"releases:read", "releases:write",
	"devices:read", "devices:write",
	"enrollments:read", "enrollments:write",
	"audit:read",
	"approvals:read", "approvals:write", "approvals:force",
	"entitlements:read", "entitlements:write",
}

func TestPermissionsNameReadingDecidingAndForcingApprovals(t *testing.T) {
	listed := []string{}
	for _, p := range Permissions() {
		listed = append(listed, p.Resource+":"+p.Action)
	}
	for _, want := range []string{"approvals:read", "approvals:write", "approvals:force"} {
		if !slices.Contains(listed, want) {
			t.Errorf("the permissions are %v, want them to name %s", listed, want)
		}
	}
	if !slices.Equal(listed, fleetPermissions) {
		t.Errorf("the permissions are %v, want %v", listed, fleetPermissions)
	}
}

func TestTokenAcceptsEachFleetPermission(t *testing.T) {
	ts := newTestServer(t)
	userID := ts.createLocalUser(t, "agent")

	for _, p := range fleetPermissions {
		t.Run(p, func(t *testing.T) {
			status, raw := ts.createToken(t, userID, p)
			if status != http.StatusCreated {
				t.Fatalf("create token with %s: status %d, want 201: %s", p, status, raw)
			}
			var tok struct {
				Permissions []string `json:"permissions"`
			}
			decode(t, raw, &tok)
			if !slices.Contains(tok.Permissions, p) {
				t.Errorf("token permissions %v, want them to list %s", tok.Permissions, p)
			}
		})
	}
}

func TestTokenWithUnregisteredPermissionIsRefused(t *testing.T) {
	ts := newTestServer(t)
	userID := ts.createLocalUser(t, "agent")
	before := ts.tokenCount(t, userID)

	status, raw := ts.createToken(t, userID, "bogus:read")

	if status != http.StatusBadRequest {
		t.Fatalf("status %d, want 400: %s", status, raw)
	}
	var e errorBody
	decode(t, raw, &e)
	if e.Error.Code != http.StatusBadRequest {
		t.Errorf("error.code %d, want 400", e.Error.Code)
	}
	if e.Error.ErrorType != "invalid-request" {
		t.Errorf("error.error_type %q, want invalid-request", e.Error.ErrorType)
	}
	if !strings.Contains(e.Error.Message, "bogus:read") {
		t.Errorf("error.message %q does not name bogus:read", e.Error.Message)
	}
	if after := ts.tokenCount(t, userID); after != before {
		t.Errorf("token count %d after the refusal, want %d", after, before)
	}
}
