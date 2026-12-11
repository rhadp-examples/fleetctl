package cli

import (
	"net/http"
	"net/url"
	"strconv"

	"github.com/spf13/cobra"
	"github.com/txsvc/apikit"
)

// newAuditCmd returns the command group audit.
func newAuditCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "audit",
		Short: "Read the audit log of the fleet service",
	}
	cmd.AddCommand(newAuditListCmd())
	return cmd
}

// newAuditListCmd returns `audit list`: GET /audit with the filters given.
func newAuditListCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List audit log entries, newest first",
		Args:  cobra.NoArgs,
		Annotations: map[string]string{
			"auth":   "api_key",
			"method": http.MethodGet,
			"path":   "/audit",
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			client, err := ClientFromCmd(cmd)
			if err != nil {
				return apikit.CLIHandleError(cmd, err)
			}
			result, err := client.Do(cmd.Context(), http.MethodGet, "/audit", auditQuery(cmd), nil)
			if err != nil {
				return apikit.CLIHandleError(cmd, err)
			}
			return apikit.CLIPrintResult(cmd, result)
		},
	}
	cmd.Flags().String("since", "", "Only entries at or after this time (RFC 3339)")
	cmd.Flags().String("user", "", "Only entries made by this user id, or admin-token")
	cmd.Flags().String("resource", "", "Only entries on this resource or below it")
	cmd.Flags().Int("limit", 0, "Most entries to return (1-1000; the fleet service's default when left out)")
	cmd.Flags().String("cursor", "", "Continue after the page that returned this next_cursor")
	return cmd
}

// auditQuery returns the query of `audit list`: the filters given on the
// command line, and no others.
func auditQuery(cmd *cobra.Command) url.Values {
	q := url.Values{}
	for _, name := range []string{"since", "user", "resource", "cursor"} {
		if f := cmd.Flags().Lookup(name); f.Changed {
			q.Set(name, f.Value.String())
		}
	}
	if cmd.Flags().Changed("limit") {
		limit, _ := cmd.Flags().GetInt("limit")
		q.Set("limit", strconv.Itoa(limit))
	}
	return q
}
