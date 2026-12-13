package mcpserver

import (
	"context"
	"encoding/json"
	"net/http"
)

// Route is the REST request an action sends: its method and its path below
// /api/v1, and the path of its other endpoint when it has two.
type Route struct {
	Method string
	Path   string
	OrPath string
}

// Routes returns the route of every action, by the name of its tool, for
// the tests of the package.
func Routes() map[string]Route {
	routes := map[string]Route{}
	for _, a := range actions() {
		routes[a.Name] = Route{Method: a.Method, Path: a.Path, OrPath: a.OrPath}
	}
	return routes
}

// Authenticated returns the handler of /mcp's credential check with validate
// in place of apikit's check against the database: it passes a request on to
// next only when validate accepts its Authorization header.
func Authenticated(validate func(ctx context.Context, header string) error, next http.Handler) http.Handler {
	return &authenticated{validate: validate, next: next}
}

// Chosen returns the action a as a call with args sends it, without the
// check of the registry that every registered action has passed.
func Chosen(a Action, args map[string]json.RawMessage) (Action, error) {
	return a.chosen(args)
}
