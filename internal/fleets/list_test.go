package fleets_test

import (
	"math/rand"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/txsvc/fleetctl/internal/catalog"
	"github.com/txsvc/fleetctl/internal/fleetd/fleetdtest"
	"github.com/txsvc/fleetctl/internal/fleets"
)

// listPages follows a list from its first page, path with query, through
// each next_cursor to its last page with the admin token, fails the test
// unless every page is answered with 200, and returns each page's items.
func listPages[T any](t *testing.T, svc *fleetdtest.Service, path, query string) [][]T {
	t.Helper()
	var pages [][]T
	cursor := ""
	for {
		q, err := url.ParseQuery(query)
		if err != nil {
			t.Fatalf("parse query %q: %v", query, err)
		}
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		target := path
		if len(q) > 0 {
			target += "?" + q.Encode()
		}
		status, raw := svc.Do(t, http.MethodGet, target, svc.AdminToken, nil)
		if status != http.StatusOK {
			t.Fatalf("list %s: status %d, want 200: %s", target, status, raw)
		}
		var page catalog.Page[T]
		fleetdtest.Decode(t, raw, &page)
		pages = append(pages, page.Items)
		if page.NextCursor == "" {
			return pages
		}
		if len(pages) > 1000 {
			t.Fatalf("list %s: more than 1000 pages", path)
		}
		cursor = page.NextCursor
	}
}

// listDIDs returns the DIDs of every device GET /devices with query lists,
// following its pages, in the order listed.
func listDIDs(t *testing.T, svc *fleetdtest.Service, query string) []string {
	t.Helper()
	dids := []string{}
	for _, page := range listPages[fleets.Device](t, svc, "/api/v1/devices", query) {
		for _, d := range page {
			dids = append(dids, d.DID)
		}
	}
	return dids
}

func TestDevicesAreListedInTheOrderOfTheirDIDsPageByPage(t *testing.T) {
	svc := startWithCatalog(t)
	// Added in a shuffled order, so that the order listed is the list's own.
	order := rand.New(rand.NewSource(1)).Perm(250)
	for _, n := range order {
		mustAddDevice(t, svc, didOf(n+1), "demo-a", nil)
	}

	pages := listPages[fleets.Device](t, svc, "/api/v1/devices", "")
	var sizes []int
	var dids []string
	for _, page := range pages {
		sizes = append(sizes, len(page))
		for _, d := range page {
			dids = append(dids, d.DID)
		}
	}
	if want := []int{100, 100, 50}; !slices.Equal(sizes, want) {
		t.Errorf("pages of %v devices, want %v", sizes, want)
	}
	if len(dids) != 250 {
		t.Fatalf("listed %d devices, want 250", len(dids))
	}
	for i := 1; i < len(dids); i++ {
		if dids[i-1] >= dids[i] {
			t.Fatalf("device %d listed is %s after %s, want the DIDs ascending and distinct", i, dids[i], dids[i-1])
		}
	}

	// Each listed item is the whole device object, as a show answers it.
	shown := showDeviceObject(t, svc, didOf(1))
	if got := pages[0][0]; !reflect.DeepEqual(got, shown) {
		t.Errorf("first device listed %+v, want %+v", got, shown)
	}

	if sizes := len(listPages[fleets.Device](t, svc, "/api/v1/devices", "limit=1000")); sizes != 1 {
		t.Errorf("limit=1000 listed 250 devices on %d pages, want 1", sizes)
	}
}

func TestFleetsAreListedInTheOrderOfTheirNamesPageByPage(t *testing.T) {
	svc := startWithCatalog(t)
	names := []string{"f-c", "f-a", "f-e", "f-b", "f-d"}
	for _, name := range names {
		mustCreateFleet(t, svc, map[string]any{"name": name, "device_type": "demo-a", "selector": map[string]string{"id": name}})
	}

	pages := listPages[fleet](t, svc, "/api/v1/fleets", "limit=2")
	var sizes []int
	var listed []string
	for _, page := range pages {
		sizes = append(sizes, len(page))
		for _, f := range page {
			listed = append(listed, f.Name)
		}
	}
	if want := []int{2, 2, 1}; !slices.Equal(sizes, want) {
		t.Errorf("pages of %v fleets, want %v", sizes, want)
	}
	if want := []string{"f-a", "f-b", "f-c", "f-d", "f-e"}; !slices.Equal(listed, want) {
		t.Errorf("listed %v, want %v", listed, want)
	}

	// Each listed item is the whole fleet object, as a show answers it.
	var shown fleet
	fleetdtest.Decode(t, showFleet(t, svc, "f-a"), &shown)
	if got := pages[0][0]; !reflect.DeepEqual(got, shown) {
		t.Errorf("first fleet listed %+v, want %+v", got, shown)
	}

	if all := listPages[fleet](t, svc, "/api/v1/fleets", ""); len(all) != 1 || len(all[0]) != 5 {
		t.Errorf("the default limit listed the 5 fleets on %d pages, want 1", len(all))
	}
}

func TestListPagingThatCannotBeUsedIsRefusedNamingTheParameter(t *testing.T) {
	svc := startWithCatalog(t)
	mustAddDevice(t, svc, didOf(1), "demo-a", nil)
	mustAddDevice(t, svc, didOf(2), "demo-a", nil)
	mustCreateFleet(t, svc, map[string]any{"name": "f1", "device_type": "demo-a", "selector": map[string]string{"id": "1"}})
	mustCreateFleet(t, svc, map[string]any{"name": "f2", "device_type": "demo-a", "selector": map[string]string{"id": "2"}})

	// A cursor each list issued, to be refused by the other.
	cursorOf := func(path string) string {
		t.Helper()
		status, raw := svc.Do(t, http.MethodGet, path+"?limit=1", svc.AdminToken, nil)
		if status != http.StatusOK {
			t.Fatalf("list %s: status %d, want 200: %s", path, status, raw)
		}
		var page catalog.Page[map[string]any]
		fleetdtest.Decode(t, raw, &page)
		if page.NextCursor == "" {
			t.Fatalf("list %s?limit=1 answered no next_cursor: %s", path, raw)
		}
		return page.NextCursor
	}
	cursors := map[string]string{
		"/api/v1/fleets":  cursorOf("/api/v1/devices"),
		"/api/v1/devices": cursorOf("/api/v1/fleets"),
	}

	for _, path := range []string{"/api/v1/fleets", "/api/v1/devices"} {
		cases := []struct {
			query string
			names string
		}{
			{"limit=1001", "limit"},
			{"limit=0", "limit"},
			{"limit=ten", "limit"},
			{"cursor=garbage", "cursor"},
			{"cursor=" + cursors[path], "cursor"},
		}
		for _, tc := range cases {
			t.Run(path+"?"+tc.query, func(t *testing.T) {
				status, raw := svc.Do(t, http.MethodGet, path+"?"+tc.query, svc.AdminToken, nil)
				if status != http.StatusBadRequest {
					t.Fatalf("status %d, want 400: %s", status, raw)
				}
				e := fleetdtest.DecodeError(t, raw)
				if e.Error.ErrorType != "invalid-request" || !strings.Contains(e.Error.Message, tc.names) {
					t.Errorf("error %+v, want invalid-request naming %s", e.Error, tc.names)
				}
			})
		}
	}
}

func TestDeviceListReturnsOnlyTheDevicesMatchingEveryFilter(t *testing.T) {
	svc := startWithCatalog(t)
	mustAddDevice(t, svc, didOf(1), "demo-a", map[string]string{"region": "eu", "role": "a"})
	mustAddDevice(t, svc, didOf(2), "demo-a", map[string]string{"region": "eu", "role": "b"})
	mustAddDevice(t, svc, didOf(3), "demo-a", map[string]string{"region": "us", "role": "a"})
	mustAddDevice(t, svc, didOf(4), "demo-b", map[string]string{"region": "eu", "role": "a"})
	mustAddDevice(t, svc, didOf(5), "demo-a", nil)
	mustCreateFleet(t, svc, map[string]any{"name": "f1", "device_type": "demo-a", "selector": map[string]string{"region": "eu"}})

	cases := []struct {
		query string
		want  []int
	}{
		{"", []int{1, 2, 3, 4, 5}},
		{"fleet=f1", []int{1, 2}},
		{"type=demo-a", []int{1, 2, 3, 5}},
		{"label=region=eu", []int{1, 2, 4}},
		{"label=region=eu&label=role=a", []int{1, 4}},
		{"state=Enrolled", []int{1, 2, 3, 4, 5}},
		{"fleet=f1&label=role=a", []int{1}},
		{"type=demo-b&label=role=a&state=Enrolled", []int{4}},
		{"label=region=eu&label=region=us", nil},
		{"label=zone=eu", nil},
		{"type=demo-c", nil},
		{"fleet=nope", nil},
	}
	for _, tc := range cases {
		t.Run(tc.query, func(t *testing.T) {
			want := []string{}
			for _, n := range tc.want {
				want = append(want, didOf(n))
			}
			// One device a page, so that the filters hold across pages too.
			query := "limit=1"
			if tc.query != "" {
				query += "&" + tc.query
			}
			if got := listDIDs(t, svc, query); !slices.Equal(got, want) {
				t.Errorf("listed %v, want %v", got, want)
			}
		})
	}
}

func TestDeviceListWithAMalformedFilterIsRefusedNamingIt(t *testing.T) {
	svc := startWithCatalog(t)
	mustAddDevice(t, svc, didOf(1), "demo-a", map[string]string{"region": "eu"})

	cases := []struct {
		query string
		names string
	}{
		{"label=region", "label"},
		{"label==eu", "label"},
		{"label=region=", "label"},
		{"label=region=eu&label=role", "label"},
		{"state=Sleeping", "state"},
		{"state=", "state"},
	}
	for _, tc := range cases {
		t.Run(tc.query, func(t *testing.T) {
			status, raw := svc.Do(t, http.MethodGet, "/api/v1/devices?"+tc.query, svc.AdminToken, nil)
			if status != http.StatusBadRequest {
				t.Fatalf("status %d, want 400: %s", status, raw)
			}
			e := fleetdtest.DecodeError(t, raw)
			if e.Error.ErrorType != "invalid-request" || !strings.Contains(e.Error.Message, tc.names) {
				t.Errorf("error %+v, want invalid-request naming %s", e.Error, tc.names)
			}
		})
	}
}
