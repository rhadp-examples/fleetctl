package audit

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/txsvc/apikit"
)

// testClock is a clock the test sets.
type testClock struct{ t time.Time }

func (c *testClock) now() time.Time { return c.t }

// newTestStore opens a fresh database and returns the audit log in it, on the
// clock.
func newTestStore(t *testing.T, clock *testClock) *Store {
	t.Helper()
	db, err := apikit.OpenDatabase(filepath.Join(t.TempDir(), "audit.db"))
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	s, err := NewStore(db.SqlDB, clock.now)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	return s
}

// record adds an entry at the clock's time and returns it as stored.
func record(t *testing.T, s *Store, user, action, resource string) Entry {
	t.Helper()
	e, err := s.Record(context.Background(), Entry{
		User:       user,
		Credential: Credential{Kind: "pat", ID: "tok-" + action},
		Action:     action,
		Resource:   resource,
		RequestID:  "req-" + action,
	})
	if err != nil {
		t.Fatalf("Record %s: %v", action, err)
	}
	return e
}

// actions returns the actions of entries, in order.
func actions(entries []Entry) []string {
	out := []string{}
	for _, e := range entries {
		out = append(out, e.Action)
	}
	return out
}

func TestRecordKeepsEveryFieldAndTheClocksTime(t *testing.T) {
	clock := &testClock{t: time.Date(2026, 12, 1, 12, 0, 0, 123456789, time.UTC)}
	s := newTestStore(t, clock)

	got := record(t, s, "user-1", "thing.create", "things/a")

	want := Entry{
		ID:         got.ID,
		Time:       clock.t,
		User:       "user-1",
		Credential: Credential{Kind: "pat", ID: "tok-thing.create"},
		Action:     "thing.create",
		Resource:   "things/a",
		RequestID:  "req-thing.create",
	}
	if got.ID <= 0 || !got.Time.Equal(want.Time) {
		t.Fatalf("Record = %+v, want an id and the time %s", got, want.Time)
	}
	page, err := s.List(context.Background(), Filter{})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(page.Items) != 1 {
		t.Fatalf("List = %+v, want one entry", page.Items)
	}
	listed := page.Items[0]
	if !listed.Time.Equal(want.Time) {
		t.Errorf("listed time %s, want %s", listed.Time, want.Time)
	}
	listed.Time = want.Time
	if !reflect.DeepEqual(listed, want) {
		t.Errorf("listed %+v, want %+v", listed, want)
	}
}

func TestListReturnsOnlyEntriesMatchingEveryFilter(t *testing.T) {
	base := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	clock := &testClock{t: base}
	s := newTestStore(t, clock)
	fixed := []struct{ user, action, resource string }{
		{"admin-token", "a1", "users"},
		{"user-1", "a2", "users/42"},
		{"user-1", "a3", "users-x"},
		{"admin-token", "a4", "users/42/tokens"},
		{"user-2", "a5", "things/a"},
	}
	for i, e := range fixed {
		clock.t = base.Add(time.Duration(i) * time.Hour)
		record(t, s, e.user, e.action, e.resource)
	}
	clock.t = base.Add(10 * 24 * time.Hour)

	tests := []struct {
		name   string
		filter Filter
		want   []string
	}{
		{name: "no filter", filter: Filter{}, want: []string{"a5", "a4", "a3", "a2", "a1"}},
		{name: "since alone, at or after", filter: Filter{Since: base.Add(2 * time.Hour)}, want: []string{"a5", "a4", "a3"}},
		{name: "user alone", filter: Filter{User: "user-1"}, want: []string{"a3", "a2"}},
		{name: "user admin-token", filter: Filter{User: "admin-token"}, want: []string{"a4", "a1"}},
		{name: "resource and below it, not a longer name", filter: Filter{Resource: "users"}, want: []string{"a4", "a2", "a1"}},
		{name: "resource below a resource", filter: Filter{Resource: "users/42"}, want: []string{"a4", "a2"}},
		{name: "all three", filter: Filter{Since: base.Add(time.Hour), User: "admin-token", Resource: "users"}, want: []string{"a4"}},
		{name: "matching nothing", filter: Filter{User: "nobody"}, want: []string{}},
		{name: "resource that is a prefix of a name only", filter: Filter{Resource: "user"}, want: []string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			page, err := s.List(context.Background(), tt.filter)
			if err != nil {
				t.Fatalf("List: %v", err)
			}
			if page.Items == nil {
				t.Fatal("List gave nil items, want a list")
			}
			if got := actions(page.Items); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("List(%+v) = %v, want %v", tt.filter, got, tt.want)
			}
			if page.NextCursor != "" {
				t.Errorf("next cursor %q, want none", page.NextCursor)
			}
		})
	}
}

func TestListPagesNewestFirstWithACursor(t *testing.T) {
	clock := &testClock{t: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)}
	s := newTestStore(t, clock)
	// Entries that share a timestamp keep the order they were made in.
	for _, a := range []string{"a1", "a2", "a3", "a4", "a5"} {
		record(t, s, "admin-token", a, "users")
	}

	var pages [][]string
	cursor := ""
	for {
		page, err := s.List(context.Background(), Filter{Limit: 2, Cursor: cursor})
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		pages = append(pages, actions(page.Items))
		if page.NextCursor == "" {
			break
		}
		if len(pages) > 5 {
			t.Fatalf("pages do not end: %v", pages)
		}
		cursor = page.NextCursor
	}
	want := [][]string{{"a5", "a4"}, {"a3", "a2"}, {"a1"}}
	if !reflect.DeepEqual(pages, want) {
		t.Errorf("pages %v, want %v", pages, want)
	}
}

func TestListRefusesACursorItDidNotIssue(t *testing.T) {
	s := newTestStore(t, &testClock{t: time.Now()})
	for _, cursor := range []string{"garbage", "djE6", "djE6LTE", "djI6MQ"} {
		if _, err := s.List(context.Background(), Filter{Cursor: cursor}); err != ErrInvalidCursor {
			t.Errorf("List(cursor %q) error %v, want ErrInvalidCursor", cursor, err)
		}
	}
}

func TestEntriesOlderThanTheRetentionAreNeverListedAndArePurged(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	clock := &testClock{}
	s := newTestStore(t, clock)
	for _, aged := range []struct {
		action string
		age    time.Duration
	}{
		{"aged-200d", 200 * 24 * time.Hour},
		{"aged-90d-1s", 90*24*time.Hour + time.Second},
		{"aged-89d", 89 * 24 * time.Hour},
	} {
		clock.t = now.Add(-aged.age)
		record(t, s, "admin-token", aged.action, "users")
	}
	clock.t = now

	page, err := s.List(context.Background(), Filter{})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if got := actions(page.Items); !reflect.DeepEqual(got, []string{"aged-89d"}) {
		t.Errorf("List before the removal = %v, want [aged-89d]", got)
	}

	removed, err := s.Purge(context.Background())
	if err != nil {
		t.Fatalf("Purge: %v", err)
	}
	if removed != 2 {
		t.Errorf("Purge removed %d entries, want 2", removed)
	}
	var rows int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM audit_entries`).Scan(&rows); err != nil {
		t.Fatalf("count rows: %v", err)
	}
	if rows != 1 {
		t.Errorf("the store holds %d rows after the removal, want 1", rows)
	}
}
