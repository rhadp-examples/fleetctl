package cli

import (
	"net/http"

	"github.com/spf13/cobra"
	"github.com/txsvc/apikit"
)

// newStatusCmd returns `status`: GET /status, which says whether the fleet
// service is connected to the broker and how many devices are in each state.
func newStatusCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show whether the fleet service is connected to the broker and how many devices are in each state",
		Args:  cobra.NoArgs,
		Annotations: map[string]string{
			"auth":   "api_key",
			"method": http.MethodGet,
			"path":   "/status",
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			client, err := ClientFromCmd(cmd)
			if err != nil {
				return apikit.CLIHandleError(cmd, err)
			}
			result, err := client.Do(cmd.Context(), http.MethodGet, "/status", nil, nil)
			if err != nil {
				return apikit.CLIHandleError(cmd, err)
			}
			return apikit.CLIPrintResult(cmd, result)
		},
	}
}
