package main

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/txsvc/fleetctl/internal/testutil"
)

func TestFeatureAndEntitlementCommandsSendOneRequestAndPrintTheAnswer(t *testing.T) {
	t.Parallel()
	added := `{"feature":"nav","prestage":true}`
	removed := `{"feature":"nav"}`
	granted := `{"did":"` + did1 + `","feature":"nav","until":"2030-01-31T23:59:59Z","granted_by":"u-1","granted_at":"2026-12-12T10:00:00Z"}`
	revoked := `{"did":"` + did1 + `","feature":"nav"}`
	list := `{"entitlements":[` + granted + `],"next_cursor":"next"}`
	ofFleet, ofDevice := "/api/v1/fleets/f1/features/nav", "/api/v1/devices/"+did1+"/features/nav"
	entitlement := "/api/v1/devices/" + did1 + "/entitlements/nav"
	tests := []oneRequestCase{
		{"feature add to a fleet, pre-staged", args("feature", "add", "nav", "--fleet", "f1", "--prestage"),
			http.StatusOK, added, http.MethodPut, ofFleet, url.Values{}, `{"prestage":true}`, added},
		{"feature add to a fleet", args("feature", "add", "nav", "--fleet", "f1"),
			http.StatusOK, added, http.MethodPut, ofFleet, url.Values{}, `{"prestage":false}`, added},
		{"feature add to a device", args("feature", "add", "nav", "--device", did1),
			http.StatusOK, added, http.MethodPut, ofDevice, url.Values{}, `{"prestage":false}`, added},
		{"feature add to a device, pre-staged", args("feature", "add", "nav", "--device", did1, "--prestage"),
			http.StatusOK, added, http.MethodPut, ofDevice, url.Values{}, `{"prestage":true}`, added},
		{"feature remove from a fleet", args("feature", "remove", "nav", "--fleet", "f1"),
			http.StatusOK, removed, http.MethodDelete, ofFleet, url.Values{}, "", removed},
		{"feature remove from a device", args("feature", "remove", "nav", "--device", did1),
			http.StatusOK, removed, http.MethodDelete, ofDevice, url.Values{}, "", removed},
		{"entitlement grant", args("entitlement", "grant", did1, "nav"),
			http.StatusOK, granted, http.MethodPut, entitlement, url.Values{}, `{"until":null}`, granted},
		{"entitlement grant until a date", args("entitlement", "grant", did1, "nav", "--until", "2030-01-31"),
			http.StatusOK, granted, http.MethodPut, entitlement, url.Values{}, `{"until":"2030-01-31"}`, granted},
		{"entitlement grant until a time", args("entitlement", "grant", did1, "nav", "--until", "2030-01-31T12:00:00+02:00"),
			http.StatusOK, granted, http.MethodPut, entitlement, url.Values{}, `{"until":"2030-01-31T12:00:00+02:00"}`, granted},
		{"entitlement revoke", args("entitlement", "revoke", did1, "nav"),
			http.StatusOK, revoked, http.MethodDelete, entitlement, url.Values{}, "", revoked},
		{"entitlement list", args("entitlement", "list"),
			http.StatusOK, list, http.MethodGet, "/api/v1/entitlements", url.Values{}, "", list},
		{"entitlement list of a device, paged", args("entitlement", "list", "--did", did1, "--limit", "2", "--cursor", "c"),
			http.StatusOK, list, http.MethodGet, "/api/v1/entitlements", url.Values{"did": {did1}, "limit": {"2"}, "cursor": {"c"}}, "", list},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tt.check(t)
		})
	}
}

func TestFeatureCommandsWithNeitherOrBothOfFleetAndDeviceSendNoRequest(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		args []string
	}{
		{"feature add with neither", []string{"feature", "add", "nav"}},
		{"feature add with neither, pre-staged", []string{"feature", "add", "nav", "--prestage"}},
		{"feature add with both", []string{"feature", "add", "nav", "--fleet", "f1", "--device", did1}},
		{"feature remove with neither", []string{"feature", "remove", "nav"}},
		{"feature remove with both", []string{"feature", "remove", "nav", "--fleet", "f1", "--device", did1}},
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
			for _, flag := range []string{"--fleet", "--device"} {
				if !strings.Contains(env.Error.Message, flag) {
					t.Errorf("message %q does not name %s", env.Error.Message, flag)
				}
			}
			if n := len(s.received()); n != 0 {
				t.Errorf("test server got %d requests, want 0", n)
			}
		})
	}
}
