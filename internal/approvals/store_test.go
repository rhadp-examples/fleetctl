package approvals

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/txsvc/apikit"
)

// device is the DID of the tests' device.
const device = "0123456789abcdef0123456789abcdef"

// newTestStore returns a store on a fresh database that holds the device,
// in a table of the devices' DIDs alone.
func newTestStore(t *testing.T) *Store {
	t.Helper()
	db, err := apikit.OpenDatabase(filepath.Join(t.TempDir(), "approvals.db"))
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.SqlDB.Exec(`CREATE TABLE devices (did TEXT PRIMARY KEY)`); err != nil {
		t.Fatalf("create the device table: %v", err)
	}
	if _, err := db.SqlDB.Exec(`INSERT INTO devices (did) VALUES (?)`, device); err != nil {
		t.Fatalf("add the device: %v", err)
	}
	store, err := NewStore(db, func() time.Time { return time.Date(2026, 3, 1, 12, 0, 0, 0, time.FixedZone("east", 3600)) })
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	return store
}

// listing is a report that lists the changes ids as waiting for approval.
func listing(ids ...string) []byte {
	entries := []string{}
	for _, id := range ids {
		entries = append(entries, fmt.Sprintf(`{"id":%q,"kind":"app","target":"web","summary":"restart web","state":"awaiting-approval","reason":"operator-approval-missing"}`, id))
	}
	return []byte(`{"changes":[` + strings.Join(entries, ",") + `]}`)
}

func TestAnIDIsOfTheCharactersAChangeIDIsMadeOfAndNoLongerThanItsLimit(t *testing.T) {
	for id, want := range map[string]bool{
		"app-web-0123456789ab": true,
		"os-aaaaaaaaaaaa":      true,
		"app-my.app_1-removal": true,
		"A":                    true,
		// The removal and the restart of an app whose name is as long as a
		// unit's file name lets it be.
		"app-" + strings.Repeat("n", 245) + "-removal":      true,
		"app-" + strings.Repeat("n", 245) + "-0123456789ab": true,
		strings.Repeat("a", 300):                            true,
		strings.Repeat("a", 301):                            false,
		"":                                                  false,
		"app/web":                                           false,
		"app web":                                           false,
		"app-web-0123456789ab\n":                            false,
		"app-wéb":                                           false,
		"app-web'; DROP TABLE x; --":                        false,
		"..%2f":                                             false,
		"app-web\x00":                                       false,
		"app-web,os-aaaaaaaaaaaa":                           false,
	} {
		if got := ValidID(id); got != want {
			t.Errorf("ValidID(%q) is %v, want %v", id, got, want)
		}
	}
}

func TestATextOfAReportIsCutByCharactersNotBytes(t *testing.T) {
	report := []byte(`{"changes":[{"id":"app-a","state":"denied","summary":"` + strings.Repeat("é", 300) + `","reason":7}]}`)
	found := heldChanges(report)
	if len(found) != 1 {
		t.Fatalf("the report lists %d held changes, want 1", len(found))
	}
	if got, want := found[0].summary, strings.Repeat("é", 256); got != want {
		t.Errorf("the summary is cut to %d bytes, want 256 characters whole, %d bytes", len(got), len(want))
	}
	if found[0].reason != nil {
		t.Errorf("a reason that is no string is taken as %q, want none", *found[0].reason)
	}
	for _, none := range []string{``, `null`, `[]`, `{"changes":null}`, `{"changes":"app-a"}`, `{"changes":[[{"id":"app-a","state":"denied"}]]}`} {
		if found := heldChanges([]byte(none)); len(found) != 0 {
			t.Errorf("the report %s lists %d held changes, want none", none, len(found))
		}
	}
}

func TestADecisionIsTimedByTheStoresClockInUTCAndIsOneOfTheTwo(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	if _, err := store.Observe(ctx, device, listing("app-a")); err != nil {
		t.Fatalf("Observe: %v", err)
	}
	entry, err := store.Decide(ctx, device, "app-a", Approved, "someone")
	if err != nil {
		t.Fatalf("Decide: %v", err)
	}
	if entry.DecidedAt == nil || *entry.DecidedAt != "2026-03-01T11:00:00Z" {
		t.Errorf("the decision is timed %v, want the clock's time in UTC, 2026-03-01T11:00:00Z", entry.DecidedAt)
	}
	if _, err := store.Decide(ctx, device, "app-a", "maybe", "someone"); err == nil {
		t.Error("a decision that is neither approved nor denied was stored")
	}
	if decisions, err := store.Decisions(ctx, device); err != nil || len(decisions) != 1 || decisions[0].Decision != Approved {
		t.Errorf("the decisions are %v (%v), want the approval alone", decisions, err)
	}
}

func TestKeepsNothingForADIDNoDeviceHas(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	const nobody = "ffffffffffffffffffffffffffffffff"
	if _, err := store.Observe(ctx, nobody, listing("app-a")); err != nil {
		t.Fatalf("Observe: %v", err)
	}
	if entries, err := store.List(ctx, "", "", "", 10); err != nil || len(entries) != 0 {
		t.Errorf("the list holds %v (%v), want nothing of a DID no device has", entries, err)
	}
	if _, err := store.Decide(ctx, nobody, "app-a", Approved, "someone"); !errors.Is(err, ErrUnknownDevice) {
		t.Errorf("a decision for a DID no device has is %v, want ErrUnknownDevice", err)
	}
}

func TestForgetsTheChangesThatAreOverOnceADeviceHasMoreIDsThanAreKept(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	// Each report lists other changes than the one before, so that the
	// device's ids grow by a report's worth each time.
	report := func(round int) []byte {
		ids := []string{}
		for i := range MaxChanges {
			ids = append(ids, fmt.Sprintf("app-r%d-n%03d", round, i))
		}
		return listing(ids...)
	}
	rounds := maxKept/MaxChanges + 1
	for round := range rounds {
		if _, err := store.Observe(ctx, device, report(round)); err != nil {
			t.Fatalf("Observe, round %d: %v", round, err)
		}
		// Until the limit, a change that is over is told from one that
		// never was.
		if round == 1 {
			if _, err := store.Decide(ctx, device, "app-r0-n000", Approved, "someone"); !errors.Is(err, ErrNotPending) {
				t.Errorf("a decision on a change that is over is %v, want ErrNotPending", err)
			}
		}
	}
	var rows int
	if err := store.db.SqlDB.QueryRow(`SELECT COUNT(*) FROM approvals WHERE did = ?`, device).Scan(&rows); err != nil {
		t.Fatalf("count the rows: %v", err)
	}
	if rows != MaxChanges {
		t.Errorf("after %d reports of %d new changes each the device has %d rows, want the %d pending ones alone", rounds, MaxChanges, rows, MaxChanges)
	}
	if _, err := store.Decide(ctx, device, "app-r0-n000", Approved, "someone"); !errors.Is(err, ErrUnknownChange) {
		t.Errorf("a decision on a forgotten change is %v, want ErrUnknownChange", err)
	}
	if _, err := store.Decide(ctx, device, fmt.Sprintf("app-r%d-n000", rounds-1), Denied, "someone"); err != nil {
		t.Errorf("a decision on a pending change after the others were forgotten: %v", err)
	}
}

func TestAReportShowsAsForcedTheUpdatesThatSayTrueAndNameAChangeAndNoMoreThanItsLimit(t *testing.T) {
	revision := "sha256:0123456789ab" + strings.Repeat("c", 52)
	report := []byte(`{"apps":[
		{"name":"web","update":{"state":"updated","revision":"` + revision + `","forced":true}},
		{"name":"web","update":{"state":"updated","revision":"` + revision + `","forced":true}},
		{"name":"old","update":{"state":"activating","reason":"removal","revision":null,"forced":true}},
		{"name":"short","update":{"revision":"abc","forced":true}},
		{"name":"quiet","update":{"revision":"` + revision + `","forced":false}},
		{"name":"said","update":{"revision":"` + revision + `","forced":"true"}},
		{"name":"one","update":{"revision":"` + revision + `","forced":1}},
		{"name":"none","update":{"forced":true}},
		{"name":"number","update":{"revision":7,"forced":true}},
		{"name":"a/b","update":{"revision":"` + revision + `","forced":true}},
		{"name":"é","update":{"revision":"` + revision + `","forced":true}},
		{"name":"path","update":{"revision":"sha256:../../etc","forced":true}},
		{"name":7,"update":{"revision":"` + revision + `","forced":true}},
		{"name":"bare"}, 7, null, "web"
	],"os_update":{"state":"activating","digest":"` + revision + `","forced":true}}`)
	want := []string{"app-web-0123456789ab", "app-old-removal", "app-short-abc", "os-0123456789ab"}
	if got := forcedChanges(report); !slices.Equal(got, want) {
		t.Errorf("the report shows as forced %v, want %v", got, want)
	}
	for _, none := range []string{``, `null`, `[]`, `{"apps":{"name":"web"}}`, `{"apps":null,"os_update":null}`,
		`{"os_update":{"digest":null,"forced":true}}`, `{"os_update":{"digest":"` + revision + `"}}`,
		`{"os_update":[{"digest":"` + revision + `","forced":true}]}`} {
		if got := forcedChanges([]byte(none)); len(got) != 0 {
			t.Errorf("the report %s shows as forced %v, want nothing", none, got)
		}
	}

	apps := []string{}
	for i := range MaxChanges + 50 {
		apps = append(apps, fmt.Sprintf(`{"name":"n%03d","update":{"revision":"abc","forced":true}}`, i))
	}
	many := forcedChanges([]byte(`{"apps":[` + strings.Join(apps, ",") + `],"os_update":{"digest":"abc","forced":true}}`))
	if len(many) != MaxChanges || many[0] != "app-n000-abc" || many[MaxChanges-1] != fmt.Sprintf("app-n%03d-abc", MaxChanges-1) {
		t.Errorf("of %d forced updates of one report %d are taken, want the first %d", MaxChanges+51, len(many), MaxChanges)
	}
}

func TestAForceIsForOneChangeNumberNamesWhatWaitsAndNotesItSoThatAReportAddsOnlyWhatIsNew(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	const nobody = "ffffffffffffffffffffffffffffffff"
	waiting := []byte(`{"changes":[
		{"id":"app-b","state":"awaiting-approval"},{"id":"app-a","state":"awaiting-approval"},{"id":"app-denied","state":"denied"}]}`)
	if _, err := store.Observe(ctx, device, waiting); err != nil {
		t.Fatalf("Observe: %v", err)
	}
	if forced, err := store.Forced(ctx, device, 7); err != nil || forced {
		t.Fatalf("before any force the change 7 is forced: %v (%v)", forced, err)
	}

	ids, err := store.Force(ctx, []Forcing{{DID: nobody, Change: 3}, {DID: device, Change: 7}})
	if err != nil {
		t.Fatalf("Force: %v", err)
	}
	if len(ids) != 2 || ids[0] != nil || !slices.Equal(ids[1], []string{"app-a", "app-b"}) {
		t.Errorf("the force names %v, want nothing for a DID no device has and the two changes that wait, in the order of their ids", ids)
	}
	for change, want := range map[int64]bool{6: false, 7: true, 8: false} {
		if forced, err := store.Forced(ctx, device, change); err != nil || forced != want {
			t.Errorf("the change %d is forced: %v (%v), want %v", change, forced, err, want)
		}
	}
	if forced, err := store.Forced(ctx, nobody, 3); err != nil || forced {
		t.Errorf("a DID no device has is forced: %v (%v)", forced, err)
	}

	// What the command named is not new when a report shows it; what the
	// device forced later is, once.
	shows := []byte(`{"apps":[{"name":"a","update":{"revision":null,"forced":true}},
		{"name":"c","update":{"revision":"sha256:123","forced":true}}],"changes":[]}`)
	if _, err := store.Force(ctx, []Forcing{{DID: device, Change: 9}}); err != nil {
		t.Fatalf("Force again: %v", err)
	}
	if forced, _ := store.Forced(ctx, device, 7); forced {
		t.Error("after a force for the change 9 the change 7 is forced still")
	}
	if _, err := store.db.SqlDB.Exec(`INSERT INTO approval_forced (did, change_id) VALUES (?, 'app-a-removal')`, device); err != nil {
		t.Fatalf("note a change: %v", err)
	}
	for round, want := range [][]string{{"app-c-123"}, nil} {
		got, err := store.Observe(ctx, device, shows)
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("report %d adds the forced changes %v (%v), want %v", round+1, got, err, want)
		}
	}
	if got, err := store.Observe(ctx, nobody, shows); err != nil || len(got) != 0 {
		t.Errorf("a report of a DID no device has adds the forced changes %v (%v), want none", got, err)
	}

	// All of it goes with the device.
	err = store.db.WithTx(ctx, func(tx *sql.Tx) error { return store.DeviceDeleted(ctx, tx, device) })
	if err != nil {
		t.Fatalf("DeviceDeleted: %v", err)
	}
	if forced, err := store.Forced(ctx, device, 9); err != nil || forced {
		t.Errorf("after its device was deleted the change 9 is forced: %v (%v)", forced, err)
	}
	if got, err := store.Observe(ctx, device, shows); err != nil || len(got) != 2 {
		t.Errorf("for a device enrolled again the report adds %v (%v), want both changes anew", got, err)
	}
}

func TestListsAndDecidesTheHeldStopOfAFeatureAsAnyOtherChange(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	const id = "feature-heated-seats-stop"
	report := []byte(`{"changes":[{"id":"` + id + `","kind":"feature","target":"heated-seats","summary":"stop heated-seats","state":"awaiting-approval","reason":"device-not-safe"}]}`)
	if _, err := store.Observe(ctx, device, report); err != nil {
		t.Fatalf("Observe: %v", err)
	}
	entries, err := store.List(ctx, "", "", "", 10)
	if err != nil || len(entries) != 1 {
		t.Fatalf("the list holds %v (%v), want the stop of the feature alone", entries, err)
	}
	if got := entries[0]; got.ID != id || got.Kind != "feature" || got.Target != "heated-seats" || got.Summary != "stop heated-seats" ||
		got.State != "awaiting-approval" || got.Decision != nil {
		t.Errorf("the list holds %+v, want the change %s of kind feature as the device reported it, undecided", got, id)
	}
	entry, err := store.Decide(ctx, device, id, Approved, "someone")
	if err != nil {
		t.Fatalf("Decide: %v", err)
	}
	if entry.Kind != "feature" || entry.Decision == nil || *entry.Decision != Approved {
		t.Errorf("the decided change is %+v, want of kind feature and approved", entry)
	}
	if decisions, err := store.Decisions(ctx, device); err != nil || len(decisions) != 1 || decisions[0].ID != id || decisions[0].Decision != Approved {
		t.Errorf("the device is given the decisions %v (%v), want the approval of %s", decisions, err, id)
	}
}

func TestReadsTheCapitalizedStatesOfAnEarlierAgentAndOfAnEarlierDatabaseLowercase(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	report := []byte(`{"changes":[{"id":"app-a","kind":"app","target":"a","summary":"restart a","state":"AwaitingApproval"},` +
		`{"id":"app-b","kind":"app","target":"b","summary":"restart b","state":"Denied"}]}`)
	if _, err := store.Observe(ctx, device, report); err != nil {
		t.Fatalf("Observe: %v", err)
	}
	states := func() map[string]string {
		t.Helper()
		entries, err := store.List(ctx, "", "", "", 10)
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		got := map[string]string{}
		for _, e := range entries {
			got[e.ID] = e.State
		}
		return got
	}
	want := map[string]string{"app-a": StateAwaitingApproval, "app-b": StateDenied}
	if got := states(); !maps.Equal(got, want) {
		t.Errorf("an earlier agent's report is listed as %v, want %v", got, want)
	}

	// A database of the time the states were capitalized, opened again.
	if _, err := store.db.SqlDB.Exec(`UPDATE approvals SET state = CASE state WHEN ? THEN 'AwaitingApproval' ELSE 'Denied' END`, StateAwaitingApproval); err != nil {
		t.Fatalf("capitalize the stored states: %v", err)
	}
	reopened, err := NewStore(store.db, store.now)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	store = reopened
	if got := states(); !maps.Equal(got, want) {
		t.Errorf("the stored states are listed as %v after the store is opened again, want %v", got, want)
	}
	if ids, err := awaiting(ctx, store.db.SqlDB, device); err != nil || !slices.Equal(ids, []string{"app-a"}) {
		t.Errorf("the changes waiting for an approval are %v (%v), want [app-a]", ids, err)
	}
}
