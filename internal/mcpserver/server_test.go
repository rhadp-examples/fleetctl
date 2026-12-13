package mcpserver_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/txsvc/apikit"
	"github.com/txsvc/fleetctl/internal/fleetd/fleetdtest"
	"github.com/txsvc/fleetctl/internal/mcpserver"
)

// The tests of this package start the real fleet service, which sets
// XDG_CONFIG_HOME, so they run one at a time.
func TestMain(m *testing.M) {
	// apikit logs every request as JSON on stderr; the tests read answers, not logs.
	logrus.SetOutput(io.Discard)
	m.Run()
}

// everyTool is every tool the MCP server offers, one for each action of the
// fleet service, sorted by name.
var everyTool = []string{
	"approval_approve",
	"approval_deny",
	"approval_list",
	"audit_list",
	"ca_show",
	"device_delete",
	"device_label",
	"device_list",
	"device_override_clear",
	"device_override_set",
	"device_show",
	"device_type_create",
	"device_type_delete",
	"device_type_list",
	"device_type_set",
	"device_type_show",
	"device_update",
	"enrollment_approve",
	"enrollment_deny",
	"enrollment_list",
	"enrollment_reopen",
	"enrollment_token_create",
	"enrollment_token_list",
	"enrollment_token_revoke",
	"entitlement_grant",
	"entitlement_list",
	"entitlement_revoke",
	"feature_add",
	"feature_remove",
	"fleet_create",
	"fleet_delete",
	"fleet_list",
	"fleet_set",
	"fleet_show",
	"fleet_update",
	"metrics_clear",
	"metrics_set",
	"release_create",
	"release_delete",
	"release_list",
	"release_show",
	"status",
}

// bearer is an http.RoundTripper that sends every request with an
// Authorization header carrying token.
type bearer struct {
	token string
}

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(r)
}

// connect connects the SDK's own client over streamable HTTP to the fleet
// service's /mcp with token, and closes the session when the test ends.
func connect(t *testing.T, svc *fleetdtest.Service, token string) *mcp.ClientSession {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "fleetd-test", Version: "1"}, nil)
	transport := &mcp.StreamableClientTransport{
		Endpoint:             svc.URL + "/mcp",
		HTTPClient:           &http.Client{Transport: bearer{token: token}},
		MaxRetries:           -1,
		DisableStandaloneSSE: true,
	}
	session, err := client.Connect(context.Background(), transport, nil)
	if err != nil {
		t.Fatalf("connect to /mcp: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

// listTools returns every tool session's server offers, following the pages.
func listTools(t *testing.T, session *mcp.ClientSession) []*mcp.Tool {
	t.Helper()
	var tools []*mcp.Tool
	params := &mcp.ListToolsParams{}
	for {
		res, err := session.ListTools(context.Background(), params)
		if err != nil {
			t.Fatalf("tools/list: %v", err)
		}
		tools = append(tools, res.Tools...)
		if res.NextCursor == "" {
			return tools
		}
		params.Cursor = res.NextCursor
	}
}

// postRPC sends one JSON-RPC message to the fleet service's /mcp as a raw
// HTTP POST, with authorization as the Authorization header when it is not
// empty, and returns the status and the body of the answer.
func postRPC(t *testing.T, svc *fleetdtest.Service, authorization string, message any) (int, []byte) {
	t.Helper()
	raw, err := json.Marshal(message)
	if err != nil {
		t.Fatalf("marshal message: %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, svc.URL+"/mcp", bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /mcp: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return resp.StatusCode, body
}

// deviceTypeCount returns how many device types the fleet service's database
// holds.
func deviceTypeCount(t *testing.T, svc *fleetdtest.Service) int {
	t.Helper()
	var n int
	if err := svc.Server.DB().SqlDB.QueryRow(`SELECT COUNT(*) FROM device_types`).Scan(&n); err != nil {
		t.Fatalf("count device types: %v", err)
	}
	return n
}

func TestInitializeAnswersTheServiceNameVersionAndToolsCapability(t *testing.T) {
	svc := fleetdtest.Start(t)

	session := connect(t, svc, svc.AdminToken)
	initialized := session.InitializeResult()
	if initialized == nil || initialized.ServerInfo == nil {
		t.Fatalf("initialize result = %+v, want server info", initialized)
	}
	if initialized.ServerInfo.Name != "fleetd" || initialized.ServerInfo.Version == "" {
		t.Errorf("server info = %+v, want name fleetd and a version", initialized.ServerInfo)
	}
	if initialized.Capabilities == nil || initialized.Capabilities.Tools == nil {
		t.Errorf("capabilities = %+v, want the tools capability", initialized.Capabilities)
	}

	// The same handshake as a plain JSON-RPC initialize, answered with JSON.
	status, raw := postRPC(t, svc, "Bearer "+svc.AdminToken, map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "initialize",
		"params": map[string]any{
			"protocolVersion": "2025-11-25",
			"capabilities":    map[string]any{},
			"clientInfo":      map[string]any{"name": "raw", "version": "1"},
		},
	})
	if status != http.StatusOK {
		t.Fatalf("initialize: status %d, want 200: %s", status, raw)
	}
	var answer struct {
		Result struct {
			Capabilities struct {
				Tools *json.RawMessage `json:"tools"`
			} `json:"capabilities"`
			ServerInfo struct {
				Name    string `json:"name"`
				Version string `json:"version"`
			} `json:"serverInfo"`
		} `json:"result"`
	}
	fleetdtest.Decode(t, raw, &answer)
	if answer.Result.ServerInfo.Name != "fleetd" || answer.Result.ServerInfo.Version != apikit.Version {
		t.Errorf("serverInfo = %+v, want fleetd %s", answer.Result.ServerInfo, apikit.Version)
	}
	if answer.Result.Capabilities.Tools == nil {
		t.Errorf("capabilities have no tools: %s", raw)
	}
}

func TestToolListNamesEveryTool(t *testing.T) {
	svc := fleetdtest.Start(t)

	var names []string
	for _, tool := range listTools(t, connect(t, svc, svc.AdminToken)) {
		names = append(names, tool.Name)
	}
	sort.Strings(names)
	if !reflect.DeepEqual(names, everyTool) {
		t.Errorf("tools = %v, want %v", names, everyTool)
	}
}

func TestRequestsWithoutAValidCredentialAreRefusedBeforeAnyTool(t *testing.T) {
	svc := fleetdtest.Start(t)

	userID := svc.CreateLocalUser(t, "blocked")
	key, err := apikit.GenerateAPIKey(svc.Server.DB().SqlDB, userID, 0, svc.Server.Echo().Logger)
	if err != nil {
		t.Fatalf("create API key: %v", err)
	}
	if status, raw := svc.Do(t, http.MethodPost, "/api/v1/users/"+userID+"/block", svc.AdminToken, nil); status/100 != 2 {
		t.Fatalf("block user: status %d: %s", status, raw)
	}

	call := map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{
			"name": "device_type_create",
			"arguments": map[string]any{
				"name": "demo-a", "os_image_repository": "quay.io/ns/os", "architecture": "aarch64",
			},
		},
	}
	tests := []struct {
		name          string
		authorization string
		wantStatus    int
		wantType      string
	}{
		{"no Authorization header", "", http.StatusUnauthorized, "unauthenticated"},
		{"an unknown credential", "Bearer nonsense", http.StatusUnauthorized, "unauthenticated"},
		{"the API key of a blocked user", "Bearer " + key.FullKey, http.StatusForbidden, "forbidden"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			status, raw := postRPC(t, svc, tt.authorization, call)
			if status != tt.wantStatus {
				t.Fatalf("status %d, want %d: %s", status, tt.wantStatus, raw)
			}
			e := fleetdtest.DecodeError(t, raw)
			if e.Error.Code != tt.wantStatus || e.Error.ErrorType != tt.wantType || e.Error.Message == "" {
				t.Errorf("error = %+v, want code %d and error_type %s with a message", e.Error, tt.wantStatus, tt.wantType)
			}
			if n := deviceTypeCount(t, svc); n != 0 {
				t.Errorf("device types = %d, want 0", n)
			}
		})
	}
}

func TestToolListIsTheSameForEveryCaller(t *testing.T) {
	svc := fleetdtest.Start(t)
	auditor := svc.CreateToken(t, svc.CreateLocalUser(t, "auditor"), "audit:read")

	adminTools := listTools(t, connect(t, svc, svc.AdminToken))
	if len(adminTools) == 0 {
		t.Fatal("the admin token lists no tools")
	}
	admin, err := json.Marshal(adminTools)
	if err != nil {
		t.Fatalf("marshal tools: %v", err)
	}
	narrow, err := json.Marshal(listTools(t, connect(t, svc, auditor)))
	if err != nil {
		t.Fatalf("marshal tools: %v", err)
	}
	if !bytes.Equal(admin, narrow) {
		t.Errorf("tools for audit:read differ from the admin's:\n%s\nwant\n%s", narrow, admin)
	}
}

func TestACredentialCheckThatFailsForAnotherReasonIsLoggedWithoutTheCredential(t *testing.T) {
	logged := logtest.NewGlobal()
	t.Cleanup(func() { logrus.StandardLogger().ReplaceHooks(make(logrus.LevelHooks)) })
	const credential = "fleetctl_pat_secret"
	h := mcpserver.Authenticated(
		func(context.Context, string) error { return errors.New("database is locked") },
		http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("the request was passed on") }),
	)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	req.Header.Set("Authorization", "Bearer "+credential)
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Errorf("status %d, want 500", rec.Code)
	}
	if e := fleetdtest.DecodeError(t, rec.Body.Bytes()); e.Error.Code != http.StatusInternalServerError {
		t.Errorf("error = %+v, want code 500", e.Error)
	}
	var errorsLogged []string
	for _, entry := range logged.AllEntries() {
		line, err := entry.String()
		if err != nil {
			t.Fatalf("format log entry: %v", err)
		}
		if strings.Contains(line, credential) {
			t.Errorf("log entry %q holds the credential", line)
		}
		if entry.Level == logrus.ErrorLevel {
			errorsLogged = append(errorsLogged, line)
		}
	}
	if len(errorsLogged) != 1 || !strings.Contains(errorsLogged[0], "database is locked") {
		t.Errorf("error log entries %q, want one with the cause, database is locked", errorsLogged)
	}
}
