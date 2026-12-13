package cli

import (
	"net/http"

	"github.com/spf13/cobra"
	"github.com/txsvc/apikit"
)

// newCACmd returns the command group ca.
func newCACmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "ca",
		Short: "Read the certificate authority of the fleet service",
	}
	cmd.AddCommand(newCAShowCmd())
	return cmd
}

// newCAShowCmd returns `ca show`: GET /ca, open to any credential. It prints
// the answer as it is: every CA certificate the fleet service trusts,
// replacing, and the overlap with its end and the number of devices still
// under the old CA, or null without one.
func newCAShowCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "show",
		Short: "Show the CA certificates the fleet service trusts and, while a CA is replaced, the overlap",
		Args:  cobra.NoArgs,
		Annotations: map[string]string{
			"auth":   "api_key",
			"method": http.MethodGet,
			"path":   "/ca",
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			client, err := ClientFromCmd(cmd)
			if err != nil {
				return apikit.CLIHandleError(cmd, err)
			}
			result, err := client.Do(cmd.Context(), http.MethodGet, "/ca", nil, nil)
			if err != nil {
				return apikit.CLIHandleError(cmd, err)
			}
			return apikit.CLIPrintResult(cmd, result)
		},
	}
}
