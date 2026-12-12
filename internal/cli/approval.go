package cli

import (
	"net/http"
	"net/url"

	"github.com/spf13/cobra"
)

// newApprovalCmd returns the command group approval: the changes devices in
// safe mode hold back, and the operator's decisions on them.
func newApprovalCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "approval",
		Short: "List the changes devices in safe mode hold back, and approve or deny them",
	}
	cmd.AddCommand(
		newCatalogListCmd("/approvals", "List the changes devices hold back, in the order of their DIDs and then the changes' ids",
			catalogFilter{name: "did", usage: "Only the changes of this device"},
		),
		newApprovalDecideCmd("approve",
			"Approve a change a device holds back; the device activates it once it approves too"),
		newApprovalDecideCmd("deny",
			"Deny a change a device holds back; it stays staged in Denied until it is approved or leaves the desired state"),
	)
	return cmd
}

// newApprovalDecideCmd returns `approval <verb> <did> <change>`, where verb
// is approve or deny: POST /approvals/:did/:change/<verb> without a body.
// The answer is the change with the decision, who made it and when.
func newApprovalDecideCmd(verb, short string) *cobra.Command {
	return &cobra.Command{
		Use:   verb + " <did> <change>",
		Short: short,
		Args:  cobra.ExactArgs(2),
		Annotations: map[string]string{
			"auth":   "api_key",
			"method": http.MethodPost,
			"path":   "/approvals/:did/:change/" + verb,
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			return runRequest(cmd, http.MethodPost,
				"/approvals/"+url.PathEscape(args[0])+"/"+url.PathEscape(args[1])+"/"+verb, nil, nil)
		},
	}
}
