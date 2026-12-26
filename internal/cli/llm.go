package cli

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"git-assist/internal/config"
	"git-assist/internal/summarize"
)

func newLLMCmd() *cobra.Command {
	llmCmd := &cobra.Command{
		Use:   "llm",
		Short: "Manage the local llama.cpp engine and GGUF model",
	}
	var force bool
	setupCmd := &cobra.Command{
		Use:   "setup",
		Short: "Download pinned llama-server + GGUF model (SHA-256 verified) into the app data dir",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := config.Load()
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			tty := isTTY(out)
			lastBucket := int64(-1)
			progress := func(name string, done, total int64) {
				if tty {
					if total > 0 {
						pct := float64(done) * 100 / float64(total)
						fmt.Fprintf(out, "\r  ↓ %-34s %5.1f%%  %s / %s   ", truncateStr(name, 34), pct, humanBytes(done), humanBytes(total))
					} else {
						fmt.Fprintf(out, "\r  ↓ %-34s %s   ", truncateStr(name, 34), humanBytes(done))
					}
					if total > 0 && done >= total {
						fmt.Fprintln(out)
					}
					return
				}
				if total > 0 {
					pct := done * 100 / total
					bucket := pct / 25
					if bucket != lastBucket || done >= total {
						lastBucket = bucket
						fmt.Fprintf(out, "  ↓ %s: %d%% (%s / %s)\n", name, pct, humanBytes(done), humanBytes(total))
					}
				} else {
					fmt.Fprintf(out, "  ↓ %s: %s\n", name, humanBytes(done))
				}
			}

			res, err := summarize.SetupLLM(cmd.Context(), summarize.SetupOptions{
				DataDir:  cfg.DataDir,
				Force:    force,
				Progress: progress,
			})
			if err != nil {
				return err
			}

			serverState := styleOK.Render("downloaded & checksum verified")
			if res.ServerSkipped {
				serverState = styleMuted.Render("already present")
			}
			modelState := styleOK.Render("downloaded & sha256 verified")
			if res.ModelSkipped {
				modelState = styleMuted.Render("already present (sha256 verified)")
			}
			lines := []string{
				styleTitle.Render("Local LLM ready"),
				"",
				kv("Engine", res.ServerBin+"  "+styleMuted.Render("(pinned llama.cpp "+res.Tag+")")),
				kv("Engine file", serverState),
				kv("Model", res.ModelPath),
				kv("Model file", modelState),
				kv("Data dir", cfg.DataDir),
				"",
				styleMuted.Render("Next: update-assistant prepare --repo <path> --check \"go test ./...\""),
			}
			fmt.Fprintln(out)
			fmt.Fprint(out, box(strings.Join(lines, "\n"))+"\n")
			return nil
		},
	}
	setupCmd.Flags().BoolVar(&force, "force", false, "re-download even if the files already exist")
	llmCmd.AddCommand(setupCmd)
	return llmCmd
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

func truncateStr(s string, n int) string {
	if len(s) <= n {
		return s
	}
	if n <= 1 {
		return s[:n]
	}
	return s[:n-1] + "…"
}
