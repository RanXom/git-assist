package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"git-assist/internal/api"
	"git-assist/internal/autopilot"
	"git-assist/internal/config"
	"git-assist/internal/store"
)

type serveOptions struct {
	host          string
	port          int
	watchRepo     string
	interval      time.Duration
	quiet         time.Duration
	push          bool
	pushProtected bool
	check         string
}

func newServeCmd() *cobra.Command {
	var opts serveOptions
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Start the local approval dashboard + JSON API (with optional autopilot watching a repo)",
		Long: "Serves the approval dashboard and JSON API on 127.0.0.1.\n" +
			"With --watch-repo the same process also runs the autopilot: it watches the repository,\n" +
			"auto-commits completed changes (and pushes them) and escalates anything unsafe or\n" +
			"unfinished to the approval queue.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := config.Load()
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			// Dashboard/autopilot logs are useful; default to info unless LOG_LEVEL overrides.
			logger := loggerFor(cmd.ErrOrStderr(), slog.LevelInfo)

			app, err := openApp(cfg, logger)
			if err != nil {
				return err
			}
			defer app.Close()

			// Autopilot settings (flags override env config; used only with --watch-repo).
			autoCfg := autopilot.ConfigFrom(cfg)
			if cmd.Flags().Changed("interval") {
				if opts.interval <= 0 {
					return fmt.Errorf("--interval must be positive")
				}
				autoCfg.Interval = opts.interval
			}
			if cmd.Flags().Changed("quiet") {
				if opts.quiet < 0 {
					return fmt.Errorf("--quiet must be >= 0")
				}
				autoCfg.Quiet = opts.quiet
			}
			if cmd.Flags().Changed("push") {
				autoCfg.Push = opts.push
			}
			if cmd.Flags().Changed("push-protected") {
				autoCfg.PushProtected = opts.pushProtected
			}
			if cmd.Flags().Changed("check") {
				autoCfg.CheckCommand = strings.TrimSpace(opts.check)
			}
			var auto *autopilot.Controller
			if strings.TrimSpace(opts.watchRepo) != "" {
				auto = autopilot.New(cfg, app.store, app.pipe, app.sm, logger, opts.watchRepo, autoCfg)
			}
			var autoIface api.AutopilotControl
			if auto != nil {
				autoIface = auto
			}

			srv, err := api.NewServer(app.pipe, logger, autoIface)
			if err != nil {
				return err
			}

			addr := net.JoinHostPort(opts.host, strconv.Itoa(opts.port))
			ln, err := net.Listen("tcp", addr)
			if err != nil {
				return fmt.Errorf("listen on %s: %w", addr, err)
			}
			httpSrv := &http.Server{
				Addr:              addr,
				Handler:           srv.Handler(),
				ReadHeaderTimeout: 10 * time.Second,
			}

			pending, _ := app.pipe.ListRuns(cmd.Context(), store.StatusPendingApproval, 100)
			lines := []string{
				styleTitle.Render("Approval dashboard"),
				"",
				kv("URL", "http://"+ln.Addr().String()),
				kv("DB", cfg.DBPath),
				kv("LLM mode", cfg.LLMMode),
				kv("Queue", fmt.Sprintf("%d pending run(s)", len(pending))),
			}
			if auto != nil {
				lines = append(lines,
					kv("Autopilot", "watching "+opts.watchRepo),
					kv("  every", fmt.Sprintf("%s · quiet %s · %s", autoCfg.Interval, autoCfg.Quiet, checkRequirement(autoCfg))),
					kv("  push", pushSummary(autoCfg)),
				)
			}
			lines = append(lines, "", styleMuted.Render("Queue auto-refreshes in the browser · Ctrl+C to stop"))
			fmt.Fprint(out, box(strings.Join(lines, "\n"))+"\n")

			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()

			if auto != nil {
				go func() {
					_ = auto.Run(ctx, func(res *autopilot.Result) {
						fmt.Fprintln(out, renderAutopilotLine(res))
					})
				}()
			}

			errCh := make(chan error, 1)
			go func() {
				if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
					errCh <- err
					return
				}
				errCh <- nil
			}()

			select {
			case <-ctx.Done():
				fmt.Fprintln(out, styleMuted.Render("shutting down…"))
				shCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_ = httpSrv.Shutdown(shCtx)
				return nil
			case err := <-errCh:
				return err
			}
		},
	}
	cmd.Flags().StringVar(&opts.host, "host", "127.0.0.1", "bind address (keep 127.0.0.1 for local-only access)")
	cmd.Flags().IntVar(&opts.port, "port", 8000, "port to listen on")
	cmd.Flags().StringVar(&opts.watchRepo, "watch-repo", "", "enable autopilot: watch this repository, auto-commit stable changes and push")
	cmd.Flags().DurationVar(&opts.interval, "interval", 0, "autopilot cycle interval (default AUTOPILOT_INTERVAL_SECONDS, 5m)")
	cmd.Flags().DurationVar(&opts.quiet, "quiet", 0, "autopilot quiet period before committing (default AUTOPILOT_QUIET_SECONDS, 2m); 0 = commit on first stable detection")
	cmd.Flags().BoolVar(&opts.push, "push", false, "autopilot pushes after committing (default AUTOPILOT_PUSH; use --push=false to disable)")
	cmd.Flags().BoolVar(&opts.pushProtected, "push-protected", false, "autopilot pushes protected branches (main/master) directly instead of mirroring to autosave/<branch> (default AUTOPILOT_PUSH_PROTECTED=false)")
	cmd.Flags().StringVar(&opts.check, "check", "", "check command for autopilot cycles (default DEFAULT_CHECK_COMMAND; --check \"\" skips checks)")
	return cmd
}

func joinLines(lines []string) string {
	out := ""
	for i, l := range lines {
		if i > 0 {
			out += "\n"
		}
		out += l
	}
	return out
}

// checkRequirement renders how autopilot treats checks.
func checkRequirement(c autopilot.Config) string {
	if !c.RequireChecks {
		return "checks optional"
	}
	if strings.TrimSpace(c.CheckCommand) == "" {
		return "checks required (none configured → skipped)"
	}
	return "checks required: " + c.CheckCommand
}

// pushSummary renders the autopilot push policy.
func pushSummary(c autopilot.Config) string {
	if !c.Push {
		return "off (commits stay local)"
	}
	if c.PushProtected {
		return "on · direct push allowed to " + strings.Join(c.ProtectedBranches, ", ") + " (fast-forward, never forced)"
	}
	return "on · protected branches (" + strings.Join(c.ProtectedBranches, ", ") + ") mirror to " + c.AutosavePrefix + "<branch>; other branches push to upstream"
}
