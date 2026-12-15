package main

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/rhadp/fleetctl/internal/testutil"
)

func TestEnrollmentCommandsSendOneRequestAndPrintTheAnswer(t *testing.T) {
	t.Parallel()
	oneToken := `{"items":[{"id":"et_1","token":"fet_plaintext-1","expires_at":"2026-12-12T10:00:00Z","created_at":"2026-12-11T10:00:00Z"}]}`
	threeTokens := `{"items":[` +
		`{"id":"et_1","token":"fet_plaintext-1","expires_at":"2026-12-13T10:00:00Z","created_at":"2026-12-11T10:00:00Z"},` +
		`{"id":"et_2","token":"fet_plaintext-2","expires_at":"2026-12-13T10:00:00Z","created_at":"2026-12-11T10:00:00Z"},` +
		`{"id":"et_3","token":"fet_plaintext-3","expires_at":"2026-12-13T10:00:00Z","created_at":"2026-12-11T10:00:00Z"}]}`
	tokenList := `{"items":[{"id":"et_1","state":"unused","expires_at":"2026-12-12T10:00:00Z","created_at":"2026-12-11T10:00:00Z","used_by":null}],"next_cursor":"next"}`
	requestList := `{"items":[{"did":"` + did1 + `","state":"pending","device_type":"demo-a","architecture":"aarch64"}],"next_cursor":"next"}`
	approved := `{"did":"` + did1 + `","state":"approved"}`
	rejected := `{"did":"` + did1 + `","state":"rejected","reason":"not ours"}`
	pending := `{"did":"` + did1 + `","state":"pending"}`
	decide := "/api/v1/enrollments/" + did1
	tests := []oneRequestCase{
		{"token create with the fleet service's defaults", args("enrollment", "token", "create"),
			http.StatusCreated, oneToken, http.MethodPost, "/api/v1/enrollment-tokens", url.Values{}, `{}`, oneToken},
		{"token create with a count and a ttl", args("enrollment", "token", "create", "--count", "3", "--ttl", "48h"),
			http.StatusCreated, threeTokens, http.MethodPost, "/api/v1/enrollment-tokens", url.Values{}, `{"count":3,"ttl":"48h"}`, threeTokens},
		{"token create with a ttl in days", args("enrollment", "token", "create", "--ttl", "7d"),
			http.StatusCreated, oneToken, http.MethodPost, "/api/v1/enrollment-tokens", url.Values{}, `{"ttl":"7d"}`, oneToken},
		{"token list", args("enrollment", "token", "list"),
			http.StatusOK, tokenList, http.MethodGet, "/api/v1/enrollment-tokens", url.Values{}, "", tokenList},
		{"token list with limit and cursor", args("enrollment", "token", "list", "--limit", "5", "--cursor", "abc"),
			http.StatusOK, tokenList, http.MethodGet, "/api/v1/enrollment-tokens", url.Values{"limit": {"5"}, "cursor": {"abc"}}, "", tokenList},
		{"token revoke", args("enrollment", "token", "revoke", "et_1"),
			http.StatusNoContent, "", http.MethodDelete, "/api/v1/enrollment-tokens/et_1", url.Values{}, "", `{}`},
		{"list", args("enrollment", "list"),
			http.StatusOK, requestList, http.MethodGet, "/api/v1/enrollments", url.Values{}, "", requestList},
		{"list by state", args("enrollment", "list", "--state", "pending"),
			http.StatusOK, requestList, http.MethodGet, "/api/v1/enrollments", url.Values{"state": {"pending"}}, "", requestList},
		{"list with limit and cursor", args("enrollment", "list", "--state", "rejected", "--limit", "2", "--cursor", "c"),
			http.StatusOK, requestList, http.MethodGet, "/api/v1/enrollments",
			url.Values{"state": {"rejected"}, "limit": {"2"}, "cursor": {"c"}}, "", requestList},
		{"approve without labels", args("enrollment", "approve", did1),
			http.StatusOK, approved, http.MethodPost, decide + "/approve", url.Values{}, "", approved},
		{"approve with two labels", args("enrollment", "approve", did1, "--label", "a=b", "--label", "c=d"),
			http.StatusOK, approved, http.MethodPost, decide + "/approve", url.Values{}, `{"labels":{"a":"b","c":"d"}}`, approved},
		{"approve with a label value holding = and -", args("enrollment", "approve", did1, "--label", "url=https://x/?a=b", "--label", "zone=eu-1"),
			http.StatusOK, approved, http.MethodPost, decide + "/approve", url.Values{}, `{"labels":{"url":"https://x/?a=b","zone":"eu-1"}}`, approved},
		{"deny with a reason", args("enrollment", "deny", did1, "--reason", "not ours"),
			http.StatusOK, rejected, http.MethodPost, decide + "/deny", url.Values{}, `{"reason":"not ours"}`, rejected},
		{"reopen", args("enrollment", "reopen", did1),
			http.StatusOK, pending, http.MethodPost, decide + "/reopen", url.Values{}, "", pending},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tt.check(t)
		})
	}
}

func TestEnrollmentCommandsThatCannotBeSentAreUsageErrorsAndSendNoRequest(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		args  []string
		named string // what the message must name
	}{
		{"deny without a reason", []string{"enrollment", "deny", did1}, "reason"},
		{"approve with a label without =", []string{"enrollment", "approve", did1, "--label", "a=b", "--label", "zone"}, "--label"},
		{"approve with a label without a key", []string{"enrollment", "approve", did1, "--label", "=b"}, "--label"},
		{"approve with a label without a value", []string{"enrollment", "approve", did1, "--label", "a="}, "--label"},
		{"approve with a label removal", []string{"enrollment", "approve", did1, "--label", "a-"}, "--label"},
		{"token create with a count that is a word", []string{"enrollment", "token", "create", "--count", "three"}, "--count"},
		{"token create with a count that is a fraction", []string{"enrollment", "token", "create", "--count", "1.5"}, "--count"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s, flags := startCatalogServer(t, http.StatusOK, `{}`)
			stdout, stderr, exit := runFleetctl(t, nil, append(tt.args, flags...)...)
			if exit != 2 {
				t.Errorf("exit = %d, want 2; stdout: %s stderr: %s", exit, stdout, stderr)
			}
			var env errorEnvelope
			testutil.DecodeOneJSON(t, stdout, &env)
			if env.Error == nil {
				t.Fatalf("stdout is not an error envelope: %s", stdout)
			}
			if env.Error.ErrorType != "usage" || env.Error.Code != 2 {
				t.Errorf("error = {code %d, error_type %q, message %q}, want {code 2, error_type \"usage\"}",
					env.Error.Code, env.Error.ErrorType, env.Error.Message)
			}
			if !strings.Contains(env.Error.Message, tt.named) {
				t.Errorf("message %q does not name %s", env.Error.Message, tt.named)
			}
			if n := len(s.received()); n != 0 {
				t.Errorf("test server got %d requests, want 0", n)
			}
		})
	}
}

func TestEnrollmentApproveRefusalIsPrintedUnchanged(t *testing.T) {
	t.Parallel()
	tests := []struct {
		status    int
		errorType string
	}{
		{http.StatusConflict, "wrong-state"},
		{http.StatusNotFound, "unknown-enrollment"},
		{http.StatusNotFound, "unknown-device-type"},
		{http.StatusServiceUnavailable, "unavailable"},
	}
	for _, tt := range tests {
		t.Run(tt.errorType, func(t *testing.T) {
			t.Parallel()
			message := "refused by the test server: " + tt.errorType
			answer, err := json.Marshal(map[string]any{"error": map[string]any{
				"code": tt.status, "message": message, "error_type": tt.errorType,
			}})
			if err != nil {
				t.Fatal(err)
			}
			s, flags := startCatalogServer(t, tt.status, string(answer))
			stdout, stderr, exit := runFleetctl(t, nil, append([]string{"enrollment", "approve", did1, "--label", "a=b"}, flags...)...)
			if exit != 1 {
				t.Errorf("exit = %d, want 1; stdout: %s stderr: %s", exit, stdout, stderr)
			}
			var env errorEnvelope
			testutil.DecodeOneJSON(t, stdout, &env)
			if env.Error == nil {
				t.Fatalf("stdout is not an error envelope: %s", stdout)
			}
			if env.Error.Code != tt.status || env.Error.ErrorType != tt.errorType || env.Error.Message != message {
				t.Errorf("error = {%d, %q, %q}, want the server's {%d, %q, %q}",
					env.Error.Code, env.Error.ErrorType, env.Error.Message, tt.status, tt.errorType, message)
			}
			if n := len(s.received()); n != 1 {
				t.Errorf("test server got %d requests, want 1", n)
			}
		})
	}
}
