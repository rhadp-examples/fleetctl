package mcpserver

// Route is the REST request an action sends: its method and its path below
// /api/v1.
type Route struct {
	Method string
	Path   string
}

// Routes returns the route of every action, by the name of its tool, for
// the tests of the package.
func Routes() map[string]Route {
	routes := map[string]Route{}
	for _, a := range actions() {
		routes[a.name] = Route{Method: a.method, Path: a.path}
	}
	return routes
}
