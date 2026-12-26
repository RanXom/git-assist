package cli

import (
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"git-assist/internal/autopilot"
	"git-assist/internal/config"
)

type autopilotFlags struct {
	repo          string
	check         string
	interval      time.Duration
	quiet         time.Duration
	push          bool
	pushProtected bool
}

func newAutopilotCmd() *cobra.Command {
	parent := &cobra.Command{
		Use:   "autopilot",
		Short: "Autonomous mode: watch a repo, auto-commit completed changes and push",
		Long: "Autopilot watches a repository and, once changes are stable, safe and look complete,\n" +
			"stages and commits them itself (splitting independent features into separate commits)\n" +
			"and optionally pushes them. Anything unsafe or unfinished (secrets, failing checks,\n" +
			"work-in-progress verdicts, failed commits) is escalated to the normal approval queue.",
	}
	parent.AddCommand(newAutopilotRunCmd(), newAutopilotTickCmd(), newAutopilotStatusCmd())
	return parent
}

func addAutopilotFlags(cmd *cobra.Command, f *autopilotFlags) {
	cmd.Flags().StringVar(&f.repo, "repo", ".", "path to the git repository to watch")
	cmd.Flags().DurationVar(&f.interval, "interval", 0, "cycle interval (default AUTOPILOT_INTERVAL_SECONDS, 5m)")
	cmd.Flags().DurationVar(&f.quiet, "quiet", 0, "quiet period before committing (default AUTOPILOT_QUIET_SECONDS, 2m); 0 = commit on first stable detection")
	cmd.Flags().BoolVar(&f.push, "push", false, "push after committing (default AUTOPILOT_PUSH; use --push=false to disable)")
	cmd.Flags().BoolVar(&f.pushProtected, "push-protected", false, "push protected branches (main/master) directly instead of mirroring to autosave/<branch> (default AUTOPILOT_PUSH_PROTECTED=false)")
	cmd.Flags().StringVar(&f.check, "check", "", "check command overriding DEFAULT_CHECK_COMMAND (pass --check \"\" to skip checks)")
}

// apply resolves the autopilot config from env defaults plus explicitly set flags.
func (f *autopilotFlags) apply(cmd *cobra.Command, cfg config.Config) (autopilot.Config, error) {
	ctl := autopilot.ConfigFrom(cfg)
	if cmd.Flags().Changed("interval") {
		if f.interval <= 0 {
			return ctl, fmt.Errorf("--interval must be positive")
		}
		ctl.Interval = f.interval
	}
	if cmd.Flags().Changed("quiet") {
		if f.quiet < 0 {
			return ctl, fmt.Errorf("--quiet must be >= 0")
		}
		ctl.Quiet = f.quiet
	}
	if cmd.Flags().Changed("push") {
		ctl.Push = f.push
	}
	if cmd.Flags().Changed("push-protected") {
		ctl.PushProtected = f.pushProtected
	}
	if cmd.Flags().Changed("check") {
		ctl.CheckCommand = strings.TrimSpace(f.check)
	}
	return ctl, nil
}

func newAutopilotRunCmd() *cobra.Command {
	var f autopilotFlags
	cmd := &cobra.Command{
		Use:   "run",
		Short: "Watch the repository in the foreground and run autopilot cycles",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := config.Load()
			if err != nil {
				return err
			}
			ctl, err := f.apply(cmd, cfg)
			if err != nil {
				return err
			}
			out, errOut := cmd.OutOrStdout(), cmd.ErrOrStderr()
			logger := loggerFor(errOut, slog.LevelError)
			app, err := openApp(cfg, logger)
			if err != nil {
				return err
			}
			defer app.Close()
			auto := autopilot.New(cfg, app.store, app.pipe, app.sm, logger, f.repo, ctl)

			lines := []string{
				styleTitle.Render("Autopilot running"),
				"",
				kv("Repo", f.repo),
				kv("Every", ctl.Interval.String()+"  "+styleMuted.Render("(quiet "+ctl.Quiet.String()+")")),
				kv("Checks", checkRequirement(ctl)),
				kv("Push", pushSummary(ctl)),
				kv("Escalate", fmt.Sprintf("after %d stable cycle(s) of failing checks or WAIT verdicts", ctl.EscalateAfterCycles)),
				"",
				styleMuted.Render("Ctrl+C to stop"),
			}
			fmt.Fprint(out, box(strings.Join(lines, "\n"))+"\n")

			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			if err := auto.Run(ctx, func(res *autopilot.Result) {
				fmt.Fprintln(out, renderAutopilotLine(res))
			}); err != nil {
				return err
			}
			fmt.Fprintln(out, styleMuted.Render("autopilot stopped"))
			return nil
		},
	}
	addAutopilotFlags(cmd, &f)
	return cmd
}

func newAutopilotTickCmd() *cobra.Command {
	var f autopilotFlags
	cmd := &cobra.Command{
		Use:   "tick",
		Short: "Run a single autopilot cycle (for cron/systemd timers, demos or manual kicks)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := config.Load()
			if err != nil {
				return err
			}
			ctl, err := f.apply(cmd, cfg)
			if err != nil {
				return err
			}
			logger := loggerFor(cmd.ErrOrStderr(), slog.LevelError)
			app, err := openApp(cfg, logger)
			if err != nil {
				return err
			}
			defer app.Close()
			auto := autopilot.New(cfg, app.store, app.pipe, app.sm, logger, f.repo, ctl)
			res, err := auto.Cycle(cmd.Context())
			if err != nil {
				return err
			}
			st, _ := auto.Status(cmd.Context())
			fmt.Fprint(cmd.OutOrStdout(), renderAutopilotResult(res, st))
			return nil
		},
	}
	addAutopilotFlags(cmd, &f)
	return cmd
}

func newAutopilotStatusCmd() *cobra.Command {
	var repo string
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show autopilot configuration and persisted state for a repository",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := config.Load()
			if err != nil {
				return err
			}
			logger := loggerFor(cmd.ErrOrStderr(), slog.LevelError)
			app, err := openApp(cfg, logger)
			if err != nil {
				return err
			}
			defer app.Close()
			auto := autopilot.New(cfg, app.store, app.pipe, app.sm, logger, repo, autopilot.ConfigFrom(cfg))
			st, err := auto.Status(cmd.Context())
			if err != nil {
				return err
			}
			fmt.Fprint(cmd.OutOrStdout(), renderAutopilotStatus(st))
			return nil
		},
	}
	cmd.Flags().StringVar(&repo, "repo", ".", "path to the git repository")
	return cmd
}
