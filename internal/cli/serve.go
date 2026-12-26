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
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"git-assist/internal/api"
	"git-assist/internal/config"
	"git-assist/internal/store"
)

func newServeCmd() *cobra.Command {
	var (
		host string
		port int
	)
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Start the local approval dashboard + JSON API",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := config.Load()
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			// Dashboard logs are useful; default to info unless LOG_LEVEL overrides.
			logger := loggerFor(cmd.ErrOrStderr(), slog.LevelInfo)

			app, err := openApp(cfg, logger)
			if err != nil {
				return err
			}
			defer app.Close()

			srv, err := api.NewServer(app.pipe, logger, nil)
			if err != nil {
				return err
			}

			addr := net.JoinHostPort(host, strconv.Itoa(port))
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
				"",
				styleMuted.Render("Queue auto-refreshes in the browser · Ctrl+C to stop"),
			}
			fmt.Fprint(out, box(joinLines(lines))+"\n")

			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()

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
	cmd.Flags().StringVar(&host, "host", "127.0.0.1", "bind address (keep 127.0.0.1 for local-only access)")
	cmd.Flags().IntVar(&port, "port", 8000, "port to listen on")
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
