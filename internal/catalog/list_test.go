package catalog_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"testing"

	"github.com/rhadp/fleetctl/internal/fleetd/fleetdtest"
)

// listPage is one page of a list as the fleet service answers it: the names
// of its items, and its next cursor, nil when the answer has none.
type listPage struct {
	Names      []string
	NextCursor *string
}

// list sends GET path with query and the admin token, fails the test unless
// the fleet service answers 200 with a list, and returns the page.
func list(t *testing.T, svc *fleetdtest.Service, path string, query url.Values) listPage {
	t.Helper()
	if len(query) > 0 {
		path += "?" + query.Encode()
	}
	status, raw := svc.Do(t, http.MethodGet, path, svc.AdminToken, nil)
	if status != http.StatusOK {
		t.Fatalf("list %s: status %d, want 200: %s", path, status, raw)
	}
	var fields map[string]json.RawMessage
	fleetdtest.Decode(t, raw, &fields)
	if items, ok := fields["items"]; !ok || string(items) == "null" {
		t.Fatalf("list %s: answer %s has no items array", path, raw)
	}
	var body struct {
		Items []struct {
			Name string `json:"name"`
		} `json:"items"`
		NextCursor *string `json:"next_cursor"`
	}
	fleetdtest.Decode(t, raw, &body)
	p := listPage{Names: []string{}, NextCursor: body.NextCursor}
	for _, item := range body.Items {
		p.Names = append(p.Names, item.Name)
	}
	return p
}

// limitQuery is the query of a list with limit n, continuing after cursor
// when it is not empty.
func limitQuery(n int, cursor string) url.Values {
	q := url.Values{"limit": {fmt.Sprint(n)}}
	if cursor != "" {
		q.Set("cursor", cursor)
	}
	return q
}

// mustBeAscending fails the test unless names are in ascending order with no
// name twice.
func mustBeAscending(t *testing.T, names []string) {
	t.Helper()
	for i := 1; i < len(names); i++ {
		if names[i-1] >= names[i] {
			t.Fatalf("names %q and %q are out of order", names[i-1], names[i])
		}
	}
}

func TestReleaseListPagesInTheOrderOfNames(t *testing.T) {
	svc := fleetdtest.Start(t)
	mustCreateDeviceType(t, svc, demoA())
	// Created in an order unlike that of their names.
	var want []string
	for i := 250; i >= 1; i-- {
		name := fmt.Sprintf("r%03d", i)
		want = append(want, name)
		mustCreateRelease(t, svc, releaseOf(name, "demo-a"))
	}
	sort.Strings(want)

	first := list(t, svc, "/api/v1/releases", nil)
	if len(first.Names) != 100 {
		t.Fatalf("first page holds %d releases, want 100", len(first.Names))
	}
	mustBeAscending(t, first.Names)
	if first.Names[0] != "r001" {
		t.Errorf("first page starts at %s, want r001", first.Names[0])
	}
	if first.NextCursor == nil || *first.NextCursor == "" {
		t.Fatal("first page has no next_cursor, want one")
	}

	seen := map[string]bool{}
	var all []string
	page := first
	for pages := 1; ; pages++ {
		for _, name := range page.Names {
			if seen[name] {
				t.Fatalf("release %s listed twice", name)
			}
			seen[name] = true
			all = append(all, name)
		}
		if page.NextCursor == nil {
			break
		}
		if pages > 10 {
			t.Fatal("more than 10 pages for 250 releases")
		}
		page = list(t, svc, "/api/v1/releases", url.Values{"cursor": {*page.NextCursor}})
	}
	if strings.Join(all, ",") != strings.Join(want, ",") {
		t.Errorf("following the cursors listed %d releases, want the 250 in the order of their names", len(all))
	}

	whole := list(t, svc, "/api/v1/releases", limitQuery(1000, ""))
	if len(whole.Names) != 250 || whole.NextCursor != nil {
		t.Errorf("limit=1000 listed %d releases with next_cursor %v, want 250 and none", len(whole.Names), whole.NextCursor)
	}
}

func TestDeviceTypeListPagesInTheOrderOfNames(t *testing.T) {
	svc := fleetdtest.Start(t)
	for _, name := range []string{"demo-c", "demo-a", "demo-e", "demo-b", "demo-d"} {
		body := demoA()
		body["name"] = name
		mustCreateDeviceType(t, svc, body)
	}

	first := list(t, svc, "/api/v1/device-types", limitQuery(2, ""))
	if strings.Join(first.Names, ",") != "demo-a,demo-b" || first.NextCursor == nil {
		t.Fatalf("first page %v with next_cursor %v, want demo-a,demo-b and a cursor", first.Names, first.NextCursor)
	}
	second := list(t, svc, "/api/v1/device-types", limitQuery(2, *first.NextCursor))
	if strings.Join(second.Names, ",") != "demo-c,demo-d" || second.NextCursor == nil {
		t.Fatalf("second page %v with next_cursor %v, want demo-c,demo-d and a cursor", second.Names, second.NextCursor)
	}
	last := list(t, svc, "/api/v1/device-types", limitQuery(2, *second.NextCursor))
	if strings.Join(last.Names, ",") != "demo-e" || last.NextCursor != nil {
		t.Errorf("last page %v with next_cursor %v, want demo-e and none", last.Names, last.NextCursor)
	}

	whole := list(t, svc, "/api/v1/device-types", nil)
	if strings.Join(whole.Names, ",") != "demo-a,demo-b,demo-c,demo-d,demo-e" || whole.NextCursor != nil {
		t.Errorf("list without limit %v with next_cursor %v, want all five and none", whole.Names, whole.NextCursor)
	}

	// The device types are listed as they are shown.
	status, raw := svc.Do(t, http.MethodGet, "/api/v1/device-types?limit=1", svc.AdminToken, nil)
	if status != http.StatusOK {
		t.Fatalf("list: status %d: %s", status, raw)
	}
	var body struct {
		Items []deviceType `json:"items"`
	}
	fleetdtest.Decode(t, raw, &body)
	if len(body.Items) != 1 || body.Items[0] != showDeviceType(t, svc, "demo-a") {
		t.Errorf("listed %+v, want demo-a as it is shown", body.Items)
	}
}

func TestListContinuesAfterItsCursorWhenNamesBeforeItAreCreated(t *testing.T) {
	svc := fleetdtest.Start(t)
	mustCreateDeviceType(t, svc, demoA())
	for _, name := range []string{"r2", "r4", "r6"} {
		mustCreateRelease(t, svc, releaseOf(name, "demo-a"))
	}

	first := list(t, svc, "/api/v1/releases", limitQuery(2, ""))
	if strings.Join(first.Names, ",") != "r2,r4" || first.NextCursor == nil {
		t.Fatalf("first page %v with next_cursor %v, want r2,r4 and a cursor", first.Names, first.NextCursor)
	}
	mustCreateRelease(t, svc, releaseOf("r1", "demo-a"))
	mustCreateRelease(t, svc, releaseOf("r3", "demo-a"))

	rest := list(t, svc, "/api/v1/releases", limitQuery(2, *first.NextCursor))
	if strings.Join(rest.Names, ",") != "r6" || rest.NextCursor != nil {
		t.Errorf("after the cursor %v with next_cursor %v, want r6 and none", rest.Names, rest.NextCursor)
	}
}

func TestEmptyListsAnswerNoItemsAndNoCursor(t *testing.T) {
	svc := fleetdtest.Start(t)
	for _, path := range []string{"/api/v1/device-types", "/api/v1/releases", "/api/v1/releases?type=demo-a"} {
		t.Run(path, func(t *testing.T) {
			status, raw := svc.Do(t, http.MethodGet, path, svc.AdminToken, nil)
			if status != http.StatusOK {
				t.Fatalf("status %d, want 200: %s", status, raw)
			}
			var fields map[string]json.RawMessage
			fleetdtest.Decode(t, raw, &fields)
			if string(fields["items"]) != "[]" {
				t.Errorf("items %s, want []", fields["items"])
			}
			if _, ok := fields["next_cursor"]; ok {
				t.Errorf("answer %s has a next_cursor, want none", raw)
			}
		})
	}
}

func TestReleaseListFiltersByDeviceType(t *testing.T) {
	svc := fleetdtest.Start(t)
	demoB := demoA()
	demoB["name"] = "demo-b"
	mustCreateDeviceType(t, svc, demoA())
	mustCreateDeviceType(t, svc, demoB)
	for _, name := range []string{"a1", "a2", "a3"} {
		mustCreateRelease(t, svc, releaseOf(name, "demo-a"))
	}
	for _, name := range []string{"a0", "b1", "b2"} {
		mustCreateRelease(t, svc, releaseOf(name, "demo-b"))
	}

	tests := []struct {
		name  string
		query url.Values
		want  string
	}{
		{"one device type", url.Values{"type": {"demo-a"}}, "a1,a2,a3"},
		{"the other device type", url.Values{"type": {"demo-b"}}, "a0,b1,b2"},
		{"an unknown device type", url.Values{"type": {"nope"}}, ""},
		{"no device type", nil, "a0,a1,a2,a3,b1,b2"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := list(t, svc, "/api/v1/releases", tc.query)
			if got := strings.Join(p.Names, ","); got != tc.want || p.NextCursor != nil {
				t.Errorf("listed %q with next_cursor %v, want %q and none", got, p.NextCursor, tc.want)
			}
		})
	}

	// Paging keeps to the device type.
	first := list(t, svc, "/api/v1/releases", url.Values{"type": {"demo-a"}, "limit": {"2"}})
	if strings.Join(first.Names, ",") != "a1,a2" || first.NextCursor == nil {
		t.Fatalf("first page of demo-a %v with next_cursor %v, want a1,a2 and a cursor", first.Names, first.NextCursor)
	}
	rest := list(t, svc, "/api/v1/releases", url.Values{"type": {"demo-a"}, "limit": {"2"}, "cursor": {*first.NextCursor}})
	if strings.Join(rest.Names, ",") != "a3" || rest.NextCursor != nil {
		t.Errorf("second page of demo-a %v with next_cursor %v, want a3 and none", rest.Names, rest.NextCursor)
	}
}

func TestListRefusesALimitOrCursorItDidNotIssue(t *testing.T) {
	svc := fleetdtest.Start(t)
	demoB := demoA()
	demoB["name"] = "demo-b"
	mustCreateDeviceType(t, svc, demoA())
	mustCreateDeviceType(t, svc, demoB)
	mustCreateRelease(t, svc, releaseOf("r1", "demo-a"))
	mustCreateRelease(t, svc, releaseOf("r2", "demo-a"))
	deviceTypeCursor := list(t, svc, "/api/v1/device-types", limitQuery(1, "")).NextCursor
	releaseCursor := list(t, svc, "/api/v1/releases", limitQuery(1, "")).NextCursor
	if deviceTypeCursor == nil || releaseCursor == nil {
		t.Fatal("a page of one of two items has no next_cursor")
	}

	tests := []struct {
		name  string
		path  string
		query url.Values
		param string
	}{
		{"limit 0", "/api/v1/releases", url.Values{"limit": {"0"}}, "limit"},
		{"limit 1001", "/api/v1/releases", url.Values{"limit": {"1001"}}, "limit"},
		{"limit x", "/api/v1/releases", url.Values{"limit": {"x"}}, "limit"},
		{"empty limit", "/api/v1/releases", url.Values{"limit": {""}}, "limit"},
		{"device type list limit 0", "/api/v1/device-types", url.Values{"limit": {"0"}}, "limit"},
		{"device type list limit 1001", "/api/v1/device-types", url.Values{"limit": {"1001"}}, "limit"},
		{"device type list limit x", "/api/v1/device-types", url.Values{"limit": {"x"}}, "limit"},
		{"garbage cursor", "/api/v1/releases", url.Values{"cursor": {"garbage!"}}, "cursor"},
		{"device type list garbage cursor", "/api/v1/device-types", url.Values{"cursor": {"garbage!"}}, "cursor"},
		{"the device type list's cursor on the release list", "/api/v1/releases", url.Values{"cursor": {*deviceTypeCursor}}, "cursor"},
		{"the release list's cursor on the device type list", "/api/v1/device-types", url.Values{"cursor": {*releaseCursor}}, "cursor"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			status, raw := svc.Do(t, http.MethodGet, tc.path+"?"+tc.query.Encode(), svc.AdminToken, nil)
			if status != http.StatusBadRequest {
				t.Fatalf("status %d, want 400: %s", status, raw)
			}
			e := fleetdtest.DecodeError(t, raw)
			if e.Error.ErrorType != "invalid-request" {
				t.Errorf("error_type %q, want invalid-request", e.Error.ErrorType)
			}
			if !strings.Contains(e.Error.Message, tc.param) {
				t.Errorf("message %q does not name %s", e.Error.Message, tc.param)
			}
		})
	}
}
