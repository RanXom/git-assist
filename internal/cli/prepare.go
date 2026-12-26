package cli

import (
	"fmt"
	"log/slog"

	"github.com/spf13/cobra"

	"git-assist/internal/config"
	"git-assist/internal/pipeline"
)

type prepareOptions struct {
	repo   string
	staged bool
	check  string
}

func newPrepareCmd() *cobra.Command {
	var opts prepareOptions
	cmd := &cobra.Command{
		Use:   "prepare",
		Short: "Collect diff, scan secrets, run checks, draft summary -> PENDING_APPROVAL",
		Long: "Collects the reviewable diff from the repository, redacts secrets, runs the\n" +
			"check command, asks the local summarizer for a commit message / PR summary and\n" +
			"stops at PENDING_APPROVAL for a human decision. Idempotent per diff snapshot.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := config.Load()
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			errOut := cmd.ErrOrStderr()
			logger := loggerFor(errOut, slog.LevelError)
			app, err := openApp(cfg, logger)
			if err != nil {
				return err
			}
			defer app.Close()

			req := pipeline.PrepareRequest{
				RepoPath:        opts.repo,
				Staged:          opts.staged,
				CheckCommand:    opts.check,
				CheckCommandSet: cmd.Flags().Changed("check"),
				Actor:           defaultActor(),
			}

			var res *pipeline.PrepareResult
			err = runWithProgress(errOut, "Preparing update", func(onStep func(string)) error {
				req.OnProgress = onStep
				var e error
				res, e = app.pipe.Prepare(cmd.Context(), req)
				return e
			})
			if err != nil {
				return err
			}
			fmt.Fprint(out, renderPreparedPanel(res))
			return nil
		},
	}
	cmd.Flags().StringVar(&opts.repo, "repo", ".", "path to the git repository (or a directory inside it)")
	cmd.Flags().BoolVar(&opts.staged, "staged", false, "only collect staged changes (index vs HEAD)")
	cmd.Flags().StringVar(&opts.check, "check", "", "check command overriding DEFAULT_CHECK_COMMAND (pass --check \"\" to skip checks)")
	return cmd
}
