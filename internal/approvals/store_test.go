package approvals

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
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
		entries = append(entries, fmt.Sprintf(`{"id":%q,"kind":"app","target":"web","summary":"restart web","state":"AwaitingApproval","reason":"operator-approval-missing"}`, id))
	}
	return []byte(`{"changes":[` + strings.Join(entries, ",") + `]}`)
}

func TestAnIDIsOfTheCharactersAChangeIDIsMadeOfAndNoLongerThanItsLimit(t *testing.T) {
	for id, want := range map[string]bool{
		"app-web-0123456789ab":       true,
		"os-aaaaaaaaaaaa":            true,
		"app-my.app_1-removal":       true,
		"A":                          true,
		strings.Repeat("a", 200):     true,
		strings.Repeat("a", 201):     false,
		"":                           false,
		"app/web":                    false,
		"app web":                    false,
		"app-web-0123456789ab\n":     false,
		"app-wéb":                    false,
		"app-web'; DROP TABLE x; --": false,
		"..%2f":                      false,
		"app-web\x00":                false,
		"app-web,os-aaaaaaaaaaaa":    false,
	} {
		if got := ValidID(id); got != want {
			t.Errorf("ValidID(%q) is %v, want %v", id, got, want)
		}
	}
}

func TestATextOfAReportIsCutByCharactersNotBytes(t *testing.T) {
	report := []byte(`{"changes":[{"id":"app-a","state":"Denied","summary":"` + strings.Repeat("é", 300) + `","reason":7}]}`)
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
	for _, none := range []string{``, `null`, `[]`, `{"changes":null}`, `{"changes":"app-a"}`, `{"changes":[[{"id":"app-a","state":"Denied"}]]}`} {
		if found := heldChanges([]byte(none)); len(found) != 0 {
			t.Errorf("the report %s lists %d held changes, want none", none, len(found))
		}
	}
}

func TestADecisionIsTimedByTheStoresClockInUTCAndIsOneOfTheTwo(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	if err := store.Observe(ctx, device, listing("app-a")); err != nil {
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
	if err := store.Observe(ctx, nobody, listing("app-a")); err != nil {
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
		if err := store.Observe(ctx, device, report(round)); err != nil {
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
