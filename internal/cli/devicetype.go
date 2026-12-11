package cli

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"

	"github.com/spf13/cobra"
	"github.com/txsvc/apikit"
)

// noDefaultRelease is the value of --default-release that clears a device
// type's default release.
const noDefaultRelease = "none"

// newDeviceTypeCmd returns the command group device-type.
func newDeviceTypeCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "device-type",
		Short: "Define the kinds of device the fleet service knows",
	}
	cmd.AddCommand(
		newCatalogCreateCmd("/device-types", "Create a device type from a JSON file, or stdin for -"),
		newCatalogListCmd("/device-types", "List device types in the order of their names"),
		newCatalogShowCmd("/device-types", "Show a device type"),
		newDeviceTypeSetCmd(),
		newCatalogDeleteCmd("/device-types", "device type", "Delete a device type nothing refers to"),
	)
	return cmd
}

// newDeviceTypeSetCmd returns `device-type set <name> --default-release
// <release|none>`: PATCH /device-types/:name with the default release, null
// for none.
func newDeviceTypeSetCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "set <name>",
		Short: "Set or clear (with none) the default release of a device type",
		Args:  cobra.ExactArgs(1),
		Annotations: map[string]string{
			"auth":   "api_key",
			"method": http.MethodPatch,
			"path":   "/device-types/:name",
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			release, _ := cmd.Flags().GetString("default-release")
			var value any = release
			if release == noDefaultRelease {
				value = nil
			}
			body := map[string]any{"default_release": value}
			return runRequest(cmd, http.MethodPatch, "/device-types/"+url.PathEscape(args[0]), nil, body)
		},
	}
	cmd.Flags().String("default-release", "", "The release the device type's devices run by default, or none to clear it")
	_ = cmd.MarkFlagRequired("default-release")
	return cmd
}

// newCatalogCreateCmd returns `create <file>` of the collection at path: POST
// path with the JSON object of the file, or of stdin for -, read before any
// request.
func newCatalogCreateCmd(path, short string) *cobra.Command {
	return &cobra.Command{
		Use:   "create <file>",
		Short: short,
		Args:  cobra.ExactArgs(1),
		Annotations: map[string]string{
			"auth":   "api_key",
			"method": http.MethodPost,
			"path":   path,
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			object, err := readObjectFile(cmd, args[0])
			if err != nil {
				return apikit.CLIHandleError(cmd, err)
			}
			return runRequest(cmd, http.MethodPost, path, nil, object)
		},
	}
}

// newCatalogListCmd returns `list` of the collection at path: GET path with
// each of filters as a flag and query parameter of its own name, and --limit
// and --cursor, each sent only when given.
func newCatalogListCmd(path, short string, filters ...catalogFilter) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "list",
		Short: short,
		Args:  cobra.NoArgs,
		Annotations: map[string]string{
			"auth":   "api_key",
			"method": http.MethodGet,
			"path":   path,
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			q := url.Values{}
			for _, f := range filters {
				flag := cmd.Flags().Lookup(f.name)
				switch {
				case !flag.Changed:
				case f.repeatable:
					q[f.name], _ = cmd.Flags().GetStringArray(f.name)
				default:
					q.Set(f.name, flag.Value.String())
				}
			}
			if f := cmd.Flags().Lookup("cursor"); f.Changed {
				q.Set("cursor", f.Value.String())
			}
			if cmd.Flags().Changed("limit") {
				limit, _ := cmd.Flags().GetInt("limit")
				q.Set("limit", strconv.Itoa(limit))
			}
			return runRequest(cmd, http.MethodGet, path, q, nil)
		},
	}
	for _, f := range filters {
		if f.repeatable {
			cmd.Flags().StringArray(f.name, nil, f.usage)
		} else {
			cmd.Flags().String(f.name, "", f.usage)
		}
	}
	cmd.Flags().Int("limit", 0, "Most items to return (1-1000; the fleet service's default when left out)")
	cmd.Flags().String("cursor", "", "Continue after the page that returned this next_cursor")
	return cmd
}

// catalogFilter is a filter of a list command: a string flag sent as the
// query parameter of the same name. A repeatable filter is a flag that may be
// given more than once, each value sent as one more parameter of its name.
type catalogFilter struct {
	name       string
	usage      string
	repeatable bool
}

// newCatalogShowCmd returns `show <name>` of the collection at path: GET
// path/:name.
func newCatalogShowCmd(path, short string) *cobra.Command {
	return &cobra.Command{
		Use:   "show <name>",
		Short: short,
		Args:  cobra.ExactArgs(1),
		Annotations: map[string]string{
			"auth":   "api_key",
			"method": http.MethodGet,
			"path":   path + "/:name",
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			return runRequest(cmd, http.MethodGet, path+"/"+url.PathEscape(args[0]), nil, nil)
		},
	}
}

// newCatalogDeleteCmd returns `delete <name> --confirm` of the collection at
// path, whose items are called noun: DELETE path/:name. Without --confirm it
// is a confirm-required error and sends nothing.
func newCatalogDeleteCmd(path, noun, short string) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "delete <name>",
		Short: short,
		Args:  cobra.ExactArgs(1),
		Annotations: map[string]string{
			"auth":   "api_key",
			"method": http.MethodDelete,
			"path":   path + "/:name",
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if confirmed, _ := cmd.Flags().GetBool("confirm"); !confirmed {
				return apikit.CLIHandleError(cmd, newClientError(ErrorTypeConfirmRequired,
					fmt.Sprintf("deleting %s %q needs --confirm; nothing was deleted", noun, args[0]), nil))
			}
			return runRequest(cmd, http.MethodDelete, path+"/"+url.PathEscape(args[0]), nil, nil)
		},
	}
	cmd.Flags().Bool("confirm", false, "Confirm the delete")
	return cmd
}

// runRequest sends one request with cmd's client and prints the answer; an
// answer without a body, as a delete's, is printed as {}.
func runRequest(cmd *cobra.Command, method, path string, query url.Values, body any) error {
	client, err := ClientFromCmd(cmd)
	if err != nil {
		return apikit.CLIHandleError(cmd, err)
	}
	result, err := client.Do(cmd.Context(), method, path, query, body)
	if err != nil {
		return apikit.CLIHandleError(cmd, err)
	}
	if result == nil {
		result = map[string]any{}
	}
	return apikit.CLIPrintResult(cmd, result)
}
