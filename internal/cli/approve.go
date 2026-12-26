package cli

import (
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/charmbracelet/huh"
	"github.com/spf13/cobra"

	"git-assist/internal/config"
	"git-assist/internal/pipeline"
	"git-assist/internal/schema"
	"git-assist/internal/store"
)

type approveOptions struct {
	runID   string
	message string
	note    string
	push    bool
	pr      bool
	force   bool
	yes     bool
}

func newApproveCmd() *cobra.Command {
	var opts approveOptions
	cmd := &cobra.Command{
		Use:   "approve",
		Short: "Approve a pending run and commit (optionally push / open a draft PR)",
		Long: "Records the human approval (APPROVE or EDIT_AND_APPROVE) and executes the\n" +
			"approved commit on a chore/daily-update-* branch. Interactive review (Huh form)\n" +
			"runs when stdin/stdout are a terminal and --yes/--message are not given.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runApprove(cmd, opts)
		},
	}
	cmd.Flags().StringVar(&opts.runID, "run-id", "", "run id to approve (required)")
	cmd.Flags().StringVar(&opts.message, "message", "", "edited commit message (records EDIT_AND_APPROVE)")
	cmd.Flags().BoolVar(&opts.push, "push", false, "push the new branch to the git remote after committing")
	cmd.Flags().BoolVar(&opts.pr, "pr", false, "open a draft PR on GitHub after pushing (implies --push)")
	cmd.Flags().BoolVar(&opts.force, "force-override", false, "approve despite failed checks / redacted secrets (requires ALLOW_FORCE_OVERRIDE=true)")
	cmd.Flags().StringVar(&opts.note, "note", "", "note stored in the approval audit trail")
	cmd.Flags().BoolVar(&opts.yes, "yes", false, "non-interactive approval using the draft message and flags")
	_ = cmd.MarkFlagRequired("run-id")
	return cmd
}

func runApprove(cmd *cobra.Command, opts approveOptions) error {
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

	ctx := cmd.Context()
	run, _, err := app.pipe.GetRun(ctx, opts.runID)
	if err != nil {
		if errors.Is(err, store.ErrRunNotFound) {
			return fmt.Errorf("run %q not found — check `update-assistant status` for recent run ids", opts.runID)
		}
		return err
	}

	req := pipeline.ApproveRequest{
		RunID:         run.ID,
		Push:          opts.push,
		OpenPR:        opts.pr,
		ForceOverride: opts.force,
		Actor:         defaultActor(),
		Note:          opts.note,
	}

	interactive := isTTYReader(cmd.InOrStdin()) && isTTY(out) && !opts.yes &&
		run.Status == store.StatusPendingApproval && !cmd.Flags().Changed("message")

	if interactive {
		fmt.Fprint(out, renderRunDetail(run, nil))
		fmt.Fprintln(out)
		edited, push, pr, force, confirmed, err := promptApproval(run, cfg, opts)
		if err != nil {
			return explainApproveError(run, err)
		}
		if !confirmed {
			fmt.Fprintln(out, styleMuted.Render("Aborted — nothing was changed."))
			return nil
		}
		draft, _ := run.Draft()
		if draft != nil && strings.TrimSpace(edited) != strings.TrimSpace(draft.CommitMessage) {
			req.EditedMessage = edited
		}
		req.Push, req.OpenPR, req.ForceOverride = push, pr, force
	} else if cmd.Flags().Changed("message") {
		req.EditedMessage = opts.message
	}

	var res *pipeline.ApproveResult
	err = runWithProgress(errOut, "Approving and executing", func(onStep func(string)) error {
		req.OnProgress = onStep
		var e error
		res, e = app.pipe.Approve(ctx, req)
		return e
	})
	if err != nil {
		return explainApproveError(run, err)
	}
	fmt.Fprint(out, renderApprovedPanel(res))
	return nil
}

// promptApproval asks the human to review/edit the commit message, choose
// push/PR options, acknowledge blocking states, and confirm.
func promptApproval(run *store.Run, cfg config.Config, opts approveOptions) (edited string, push, pr, force, confirmed bool, err error) {
	draft, _ := run.Draft()
	report, _ := run.Verification()
	baseMsg := ""
	if draft != nil {
		baseMsg = draft.CommitMessage
	}
	edited = baseMsg
	push, pr, force = opts.push, opts.pr, opts.force

	blocking := report != nil && report.Blocking()
	if blocking && !cfg.AllowForceOverride {
		return "", false, false, false, false, &pipeline.BlockedError{RunID: run.ID, Reasons: report.BlockingReasons()}
	}

	remote := cfg.GitRemote
	if remote == "" {
		remote = "origin"
	}
	groups := []*huh.Group{
		huh.NewGroup(
			huh.NewText().
				Title("Commit message").
				Description("Edit before approving to record EDIT_AND_APPROVE").
				Value(&edited).
				Lines(3).
				Validate(schema.ValidateCommitMessage),
		),
		huh.NewGroup(
			huh.NewConfirm().Title("Push branch to " + remote + " after committing?").Value(&push),
			huh.NewConfirm().Title("Open a draft PR on GitHub? (implies push)").Value(&pr),
		),
	}
	if blocking {
		desc := strings.Join(report.BlockingReasons(), "; ")
		groups = append(groups, huh.NewGroup(
			huh.NewConfirm().
				Title("⚠ This run is blocked. Force override?").
				Description(desc).
				Value(&force).
				Affirmative("Override").
				Negative("No"),
		))
	}
	groups = append(groups, huh.NewGroup(
		huh.NewConfirm().
			Title("Approve and execute?").
			Description("The decision is written to the SQLite audit trail").
			Value(&confirmed),
	))

	form := huh.NewForm(groups...)
	if err := form.Run(); err != nil {
		if errors.Is(err, huh.ErrUserAborted) {
			return "", false, false, false, false, nil
		}
		return "", false, false, false, false, err
	}
	if !confirmed {
		return "", false, false, false, false, nil
	}
	return edited, push, pr, force, true, nil
}

// explainApproveError augments gate errors with actionable hints.
func explainApproveError(run *store.Run, err error) error {
	var blocked *pipeline.BlockedError
	var inv *store.InvalidStateError
	switch {
	case errors.As(err, &blocked):
		reasons := strings.Join(blocked.Reasons, "; ")
		if run != nil {
			// Re-read config-independent hint: override requires the env flag.
		}
		return fmt.Errorf("run is blocked: %s\n  → approve with --force-override (requires ALLOW_FORCE_OVERRIDE=true) or reject it: update-assistant reject --run-id %s", reasons, runID(run))
	case errors.Is(err, pipeline.ErrForceOverrideDisabled):
		return fmt.Errorf("%w\n  → add ALLOW_FORCE_OVERRIDE=true to your environment or .env, then retry", err)
	case errors.Is(err, pipeline.ErrWorkingTreeChanged):
		return fmt.Errorf("%w\n  → run `update-assistant prepare --repo <path>` again and approve the new run", err)
	case errors.As(err, &inv):
		if inv.Status == store.StatusRejected {
			return fmt.Errorf("%w (rejected runs are terminal; prepare a new update)", err)
		}
		if inv.Status == store.StatusFailed {
			return fmt.Errorf("%w (failed runs cannot be approved; re-run prepare with the same diff to retry)", err)
		}
		return err
	default:
		return err
	}
}

func runID(run *store.Run) string {
	if run == nil {
		return "<id>"
	}
	return run.ID
}
