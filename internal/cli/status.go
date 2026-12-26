package cli

import (
	"fmt"
	"log/slog"

	"github.com/spf13/cobra"

	"git-assist/internal/config"
)

func newStatusCmd() *cobra.Command {
	var (
		runID string
		limit int
	)
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show one run in detail (or list recent runs when --run-id is omitted)",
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
			out := cmd.OutOrStdout()
			if runID == "" {
				runs, err := app.pipe.ListRuns(cmd.Context(), "", limit)
				if err != nil {
					return err
				}
				if len(runs) == 0 {
					fmt.Fprintln(out, "No runs yet. Create one with: update-assistant prepare --repo <path>")
					return nil
				}
				fmt.Fprint(out, renderRunList(runs))
				return nil
			}
			run, events, err := app.pipe.GetRun(cmd.Context(), runID)
			if err != nil {
				return err
			}
			fmt.Fprint(out, renderRunDetail(run, events))
			return nil
		},
	}
	cmd.Flags().StringVar(&runID, "run-id", "", "run id (omit to list recent runs)")
	cmd.Flags().IntVar(&limit, "limit", 20, "number of runs to list when --run-id is omitted")
	return cmd
}
