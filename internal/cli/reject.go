package cli

import (
	"fmt"
	"log/slog"
	"strings"

	"github.com/spf13/cobra"

	"git-assist/internal/config"
	"git-assist/internal/pipeline"
)

func newRejectCmd() *cobra.Command {
	var (
		runID  string
		reason string
		actor  string
	)
	cmd := &cobra.Command{
		Use:   "reject",
		Short: "Reject a pending run (terminal state, nothing is committed)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := config.Load()
			if err != nil {
				return err
			}
			app, err := openApp(cfg, loggerFor(cmd.ErrOrStderr(), slog.LevelError))
			if err != nil {
				return err
			}
			defer app.Close()
			if strings.TrimSpace(actor) == "" {
				actor = defaultActor()
			}
			run, err := app.pipe.Reject(cmd.Context(), runID, actor, reason)
			if err != nil {
				return explainApproveError(nil, err)
			}
			fmt.Fprint(cmd.OutOrStdout(), renderRejectedPanel(run, reason))
			return nil
		},
	}
	cmd.Flags().StringVar(&runID, "run-id", "", "run id to reject (required)")
	cmd.Flags().StringVar(&reason, "reason", "", "optional rejection reason stored in the audit trail")
	cmd.Flags().StringVar(&actor, "actor", "", "who is rejecting (default: $USER)")
	_ = cmd.MarkFlagRequired("run-id")
	_ = pipeline.ErrBlocked // keep import stable for explain helpers
	return cmd
}
