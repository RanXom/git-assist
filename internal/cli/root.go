// Package cli wires the Cobra commands, the Charm-styled terminal output and
// the interactive approval form (Huh).
package cli

import (
	"context"
	"io"
	"log/slog"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"git-assist/internal/config"
	"git-assist/internal/pipeline"
	"git-assist/internal/store"
	"git-assist/internal/summarize"
)

// NewRootCmd builds the root command with all subcommands.
func NewRootCmd() *cobra.Command {
	root := &cobra.Command{
		Use:   "update-assistant",
		Short: "Human-in-the-loop daily update assistant",
		Long: "Collects local git changes, redacts secrets, runs checks, drafts a commit\n" +
			"summary with a small local model (llama.cpp), and waits for explicit human\n" +
			"approval before committing, pushing or opening a draft PR.",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.AddCommand(
		newPrepareCmd(),
		newStatusCmd(),
		newApproveCmd(),
		newRejectCmd(),
		newServeCmd(),
		newLLMCmd(),
		newAutopilotCmd(),
	)
	return root
}

// Execute runs the CLI with args and returns an error for main to print.
func Execute(args []string) error {
	root := NewRootCmd()
	root.SetArgs(args)
	return root.Execute()
}

type appCtx struct {
	cfg   config.Config
	store *store.Store
	pipe  *pipeline.Pipeline
	sm    *summarize.Service
}

func openApp(cfg config.Config, logger *slog.Logger) (*appCtx, error) {
	st, err := store.Open(context.Background(), cfg.DBPath)
	if err != nil {
		return nil, err
	}
	sm := summarize.NewService(cfg, logger)
	p := pipeline.New(cfg, st, sm, logger)
	return &appCtx{cfg: cfg, store: st, pipe: p, sm: sm}, nil
}

func (a *appCtx) Close() {
	if a.pipe != nil {
		_ = a.pipe.Close()
	}
	if a.store != nil {
		_ = a.store.Close()
	}
}

// loggerFor builds the CLI logger. Default level keeps interactive output
// clean; LOG_LEVEL=debug|info|warn|error overrides it.
func loggerFor(w io.Writer, defaultLevel slog.Level) *slog.Logger {
	lvl := defaultLevel
	switch strings.ToLower(strings.TrimSpace(os.Getenv("LOG_LEVEL"))) {
	case "debug":
		lvl = slog.LevelDebug
	case "info":
		lvl = slog.LevelInfo
	case "warn", "warning":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	}
	return slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: lvl}))
}

func isTTY(w io.Writer) bool {
	f, ok := w.(*os.File)
	return ok && term.IsTerminal(int(f.Fd()))
}

func isTTYReader(r io.Reader) bool {
	f, ok := r.(*os.File)
	return ok && term.IsTerminal(int(f.Fd()))
}

func defaultActor() string {
	if u := strings.TrimSpace(os.Getenv("USER")); u != "" {
		return u
	}
	if u := strings.TrimSpace(os.Getenv("USERNAME")); u != "" {
		return u
	}
	return "cli"
}
