package catalog

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

// DefaultListLimit is the number of items a page of a list holds when the
// request names no limit; MaxListLimit is the most a request may ask for.
const (
	DefaultListLimit = 100
	MaxListLimit     = 1000
)

// listCursorVersion prefixes what a cursor carries, so that a later format
// can tell its own cursors from these.
const listCursorVersion = "v1:"

// The lists the catalog serves, named as their collections. A cursor carries
// the name of the list that issued it.
const (
	deviceTypeList = "device-types"
	releaseList    = "releases"
)

// ListQuery is what a request to a list asks for: a page of at most Limit
// items, in the order of their names, after the name After, or from the
// first item when After is empty.
type ListQuery struct {
	Limit int
	After string
}

// Page is one page of a list, in the order of the items' names, with the
// cursor of the next page when more items remain.
type Page[T any] struct {
	Items      []T    `json:"items"`
	NextCursor string `json:"next_cursor,omitempty"`
}

// ParseListQuery reads the query parameters limit, an integer from 1 to
// MaxListLimit and DefaultListLimit when absent, and cursor, which only the
// list named list issues, of a request to that list. Its error names the
// parameter it cannot use.
func ParseListQuery(q url.Values, list string) (ListQuery, error) {
	lq := ListQuery{Limit: DefaultListLimit}
	if q.Has("limit") {
		limit, err := strconv.Atoi(q.Get("limit"))
		if err != nil || limit < 1 || limit > MaxListLimit {
			return ListQuery{}, fmt.Errorf("invalid limit: %q is not an integer from 1 to %d", q.Get("limit"), MaxListLimit)
		}
		lq.Limit = limit
	}
	if q.Has("cursor") {
		after, err := decodeListCursor(list, q.Get("cursor"))
		if err != nil {
			return ListQuery{}, err
		}
		lq.After = after
	}
	return lq, nil
}

// NewPage returns the page of the list named list that q asked for, from
// items, the items after q.After in the order of their names, of which a
// read fetches up to q.Limit+1 so that one more than the page tells that the
// list goes on. name returns an item's name.
func NewPage[T any](list string, q ListQuery, items []T, name func(T) string) Page[T] {
	if items == nil {
		items = []T{}
	}
	page := Page[T]{Items: items}
	if len(items) > q.Limit {
		page.Items = items[:q.Limit]
		page.NextCursor = encodeListCursor(list, name(page.Items[q.Limit-1]))
	}
	return page
}

// encodeListCursor returns the cursor of the page of the list named list
// after the name after: opaque to callers, base64url of
// "v1:<list>:<after>".
func encodeListCursor(list, after string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(listCursorVersion + list + ":" + after))
}

// errInvalidCursor is the error of a cursor the list was not given by itself.
var errInvalidCursor = errors.New("invalid cursor: not a cursor the fleet service issued for this list")

// decodeListCursor returns the name a cursor of encodeListCursor for the list
// named list carries.
func decodeListCursor(list, cursor string) (string, error) {
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return "", errInvalidCursor
	}
	rest, ok := strings.CutPrefix(string(raw), listCursorVersion)
	if !ok {
		return "", errInvalidCursor
	}
	after, ok := strings.CutPrefix(rest, list+":")
	if !ok || after == "" {
		return "", errInvalidCursor
	}
	return after, nil
}
