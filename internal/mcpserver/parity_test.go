package mcpserver_test

import (
	"encoding/json"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/txsvc/fleetctl/internal/cli"
	"github.com/txsvc/fleetctl/internal/mcpserver"
)

// toolJSON is a tool as tools/list sends it to a client.
type toolJSON struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	InputSchema struct {
		Type                 string                    `json:"type"`
		AdditionalProperties *bool                     `json:"additionalProperties"`
		Properties           map[string]map[string]any `json:"properties"`
		Required             []string                  `json:"required"`
	} `json:"inputSchema"`
	Annotations *struct {
		ReadOnlyHint    bool  `json:"readOnlyHint"`
		DestructiveHint *bool `json:"destructiveHint"`
	} `json:"annotations"`
}

// registeredTools returns every tool the MCP server offers, as a client sees
// it, by name.
func registeredTools(t *testing.T) map[string]toolJSON {
	t.Helper()
	tools := map[string]toolJSON{}
	for _, tool := range mcpserver.Tools() {
		raw, err := json.Marshal(tool)
		if err != nil {
			t.Fatalf("marshal tool %s: %v", tool.Name, err)
		}
		var tj toolJSON
		if err := json.Unmarshal(raw, &tj); err != nil {
			t.Fatalf("decode tool %s: %v", tool.Name, err)
		}
		tools[tj.Name] = tj
	}
	if len(tools) == 0 {
		t.Fatal("the MCP server offers no tools")
	}
	return tools
}

// commandMethods returns the HTTP method of the REST action of every fleetctl
// command that sends one, by the name its tool has: the command's words
// below the root joined with underscores, a hyphen becoming an underscore.
func commandMethods() map[string]string {
	methods := map[string]string{}
	var walk func(cmd *cobra.Command, words []string)
	walk = func(cmd *cobra.Command, words []string) {
		if method := cmd.Annotations["method"]; method != "" && !cmd.HasSubCommands() {
			methods[strings.ReplaceAll(strings.Join(words, "_"), "-", "_")] = method
		}
		for _, sub := range cmd.Commands() {
			walk(sub, append(append([]string(nil), words...), sub.Name()))
		}
	}
	walk(cli.NewRoot(), nil)
	return methods
}

func TestEveryToolSchemaIsAClosedObjectOfTypedDescribedArguments(t *testing.T) {
	for name, tool := range registeredTools(t) {
		t.Run(name, func(t *testing.T) {
			s := tool.InputSchema
			if s.Type != "object" {
				t.Errorf("inputSchema.type = %q, want object", s.Type)
			}
			if s.AdditionalProperties == nil || *s.AdditionalProperties {
				t.Errorf("inputSchema.additionalProperties = %v, want false", s.AdditionalProperties)
			}
			for arg, prop := range s.Properties {
				if prop["type"] == nil {
					t.Errorf("argument %s has no type", arg)
				}
				if d, _ := prop["description"].(string); d == "" {
					t.Errorf("argument %s has no description", arg)
				}
			}
			for _, arg := range s.Required {
				if _, ok := s.Properties[arg]; !ok {
					t.Errorf("required argument %s is not a property", arg)
				}
			}
		})
	}
}

func TestToolsRequireTheirArguments(t *testing.T) {
	tools := registeredTools(t)
	tests := []struct {
		tool string
		want []string
	}{
		{"device_show", []string{"did"}},
		{"device_type_show", []string{"name"}},
		{"release_show", []string{"name"}},
		{"fleet_show", []string{"name"}},
		{"device_list", nil},
		{"ca_show", nil},
	}
	for _, tt := range tests {
		t.Run(tt.tool, func(t *testing.T) {
			tool, ok := tools[tt.tool]
			if !ok {
				t.Fatalf("no tool %s", tt.tool)
			}
			got := append([]string(nil), tool.InputSchema.Required...)
			sort.Strings(got)
			if len(got) == 0 {
				got = nil
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("required = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestEveryToolSaysByItsAnnotationsAndDescriptionWhatItsActionDoes(t *testing.T) {
	methods := commandMethods()
	for name, tool := range registeredTools(t) {
		t.Run(name, func(t *testing.T) {
			method, ok := methods[name]
			if !ok {
				t.Fatalf("no fleetctl command for tool %s", name)
			}
			a := tool.Annotations
			if a == nil {
				t.Fatal("tool has no annotations")
			}
			desc := strings.ToLower(tool.Description)
			switch method {
			case http.MethodGet:
				if !a.ReadOnlyHint {
					t.Errorf("GET: readOnlyHint false, want true")
				}
			case http.MethodDelete:
				if a.ReadOnlyHint || a.DestructiveHint == nil || !*a.DestructiveHint {
					t.Errorf("DELETE: readOnlyHint %v, destructiveHint %v; want false, true", a.ReadOnlyHint, a.DestructiveHint)
				}
				if !strings.Contains(desc, "delete") {
					t.Errorf("DELETE: description %q does not say it deletes", tool.Description)
				}
			case http.MethodPost, http.MethodPut, http.MethodPatch:
				if a.ReadOnlyHint {
					t.Errorf("%s: readOnlyHint true, want false", method)
				}
				if !strings.Contains(desc, "change") {
					t.Errorf("%s: description %q does not say it changes", method, tool.Description)
				}
			default:
				t.Errorf("unexpected method %s", method)
			}
		})
	}
}
