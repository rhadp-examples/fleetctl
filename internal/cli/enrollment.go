package cli

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/spf13/cobra"
	"github.com/txsvc/apikit"
)

// newEnrollmentCmd returns the command group enrollment: the enrollment
// tokens an operator issues, and the decisions on the requests devices make
// with them.
func newEnrollmentCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "enrollment",
		Short: "Issue enrollment tokens and approve, deny or reopen the enrollment requests of devices",
	}
	cmd.AddCommand(
		newEnrollmentTokenCmd(),
		newCatalogListCmd("/enrollments", "List enrollment requests, newest first",
			catalogFilter{name: "state", usage: "Only requests in this state: Pending, Approved or Rejected"},
		),
		newEnrollmentApproveCmd(),
		newEnrollmentDenyCmd(),
		newEnrollmentReopenCmd(),
	)
	return cmd
}

// newEnrollmentTokenCmd returns the command group `enrollment token`.
func newEnrollmentTokenCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "token",
		Short: "Issue, list and revoke one-time enrollment tokens",
	}
	revoke := &cobra.Command{
		Use:   "revoke <id>",
		Short: "Revoke an unused enrollment token",
		Args:  cobra.ExactArgs(1),
		Annotations: map[string]string{
			"auth":   "api_key",
			"method": http.MethodDelete,
			"path":   "/enrollment-tokens/:id",
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			return runRequest(cmd, http.MethodDelete, "/enrollment-tokens/"+url.PathEscape(args[0]), nil, nil)
		},
	}
	cmd.AddCommand(
		newEnrollmentTokenCreateCmd(),
		newCatalogListCmd("/enrollment-tokens", "List enrollment tokens, newest first, without their plaintexts"),
		revoke,
	)
	return cmd
}

// newEnrollmentTokenCreateCmd returns `enrollment token create [--count n]
// [--ttl d]`: POST /enrollment-tokens with the flags given, and the fleet
// service's defaults for the others. The answer holds the tokens'
// plaintexts, which no later answer shows again. A --count that is not an
// integer is a usage error of the flag's parsing, before any request.
func newEnrollmentTokenCreateCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "create",
		Short: "Issue enrollment tokens; each plaintext is shown once and admits one enrollment request",
		Args:  cobra.NoArgs,
		Annotations: map[string]string{
			"auth":   "api_key",
			"method": http.MethodPost,
			"path":   "/enrollment-tokens",
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			body := map[string]any{}
			if cmd.Flags().Changed("count") {
				body["count"], _ = cmd.Flags().GetInt("count")
			}
			if cmd.Flags().Changed("ttl") {
				body["ttl"], _ = cmd.Flags().GetString("ttl")
			}
			return runRequest(cmd, http.MethodPost, "/enrollment-tokens", nil, body)
		},
	}
	cmd.Flags().Int("count", 0, "How many tokens to issue (1-100; 1 when left out)")
	cmd.Flags().String("ttl", "", "How long each token stays valid, such as 48h or 7d (1m-7d; 24h when left out)")
	return cmd
}

// newEnrollmentApproveCmd returns `enrollment approve <did> [--label k=v
// ...]`: POST /enrollments/:did/approve, with the labels the device gets
// when any are given and no body otherwise. A --label that is not k=v with a
// key and a value is a usage error, before any request.
func newEnrollmentApproveCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "approve <did>",
		Short: "Approve a pending enrollment request: sign the device's certificate and add the device",
		Args:  cobra.ExactArgs(1),
		Annotations: map[string]string{
			"auth":   "api_key",
			"method": http.MethodPost,
			"path":   "/enrollments/:did/approve",
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			pairs, _ := cmd.Flags().GetStringArray("label")
			var body any
			if len(pairs) > 0 {
				labels, err := approveLabels(pairs)
				if err != nil {
					return apikit.CLIHandleError(cmd, err)
				}
				body = map[string]any{"labels": labels}
			}
			return runRequest(cmd, http.MethodPost, "/enrollments/"+url.PathEscape(args[0])+"/approve", nil, body)
		},
	}
	cmd.Flags().StringArray("label", nil, "A label k=v the device gets (repeatable)")
	return cmd
}

// approveLabels returns the labels of `enrollment approve` for its --label
// pairs. A pair without =, or with an empty key or value, is a usage error
// naming the flag and the pair.
func approveLabels(pairs []string) (map[string]string, error) {
	labels := make(map[string]string, len(pairs))
	for _, pair := range pairs {
		k, v, ok := strings.Cut(pair, "=")
		if !ok || k == "" || v == "" {
			return nil, newClientError(ErrorTypeUsage,
				fmt.Sprintf("invalid --label %q: want k=v with a key and a value", pair), nil)
		}
		labels[k] = v
	}
	return labels, nil
}

// newEnrollmentDenyCmd returns `enrollment deny <did> --reason <text>`: POST
// /enrollments/:did/deny with the reason. --reason is required; without it
// the command is a usage error, before any request.
func newEnrollmentDenyCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "deny <did>",
		Short: "Reject a pending enrollment request with a reason; it stays rejected until reopened",
		Args:  cobra.ExactArgs(1),
		Annotations: map[string]string{
			"auth":   "api_key",
			"method": http.MethodPost,
			"path":   "/enrollments/:did/deny",
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			reason, _ := cmd.Flags().GetString("reason")
			body := map[string]any{"reason": reason}
			return runRequest(cmd, http.MethodPost, "/enrollments/"+url.PathEscape(args[0])+"/deny", nil, body)
		},
	}
	cmd.Flags().String("reason", "", "Why the request is rejected (1-500 characters)")
	_ = cmd.MarkFlagRequired("reason")
	return cmd
}

// newEnrollmentReopenCmd returns `enrollment reopen <did>`: POST
// /enrollments/:did/reopen without a body.
func newEnrollmentReopenCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "reopen <did>",
		Short: "Make a rejected enrollment request pending again, with no new token",
		Args:  cobra.ExactArgs(1),
		Annotations: map[string]string{
			"auth":   "api_key",
			"method": http.MethodPost,
			"path":   "/enrollments/:did/reopen",
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			return runRequest(cmd, http.MethodPost, "/enrollments/"+url.PathEscape(args[0])+"/reopen", nil, nil)
		},
	}
}
