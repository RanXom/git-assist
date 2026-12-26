// Command fakeserver is a tiny stand-in for llama-server used only in tests.
// It accepts the same CLI flags update-assistant passes, answers /health and
// /v1/chat/completions, and exits cleanly on SIGTERM.
package main

import (
	"encoding/json"
	"flag"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
)

func main() {
	fs := flag.NewFlagSet("fake-llama-server", flag.ContinueOnError)
	port := fs.Int("port", 0, "")
	host := fs.String("host", "127.0.0.1", "")
	_ = fs.String("m", "", "")
	_ = fs.String("alias", "", "")
	_ = fs.Int("c", 0, "")
	_ = fs.Int("np", 0, "")
	_ = fs.Bool("no-webui", false, "")
	_ = fs.Bool("jinja", false, "")
	if err := fs.Parse(os.Args[1:]); err != nil {
		os.Exit(2)
	}

	draft := `{"commit_message":"feat: managed fake summary","pr_title":"Managed fake PR","summary_bullets":["Fake bullet from managed server"],"risk_flags":[],"recommended_action":"READY_FOR_APPROVAL"}`

	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"message":       map[string]string{"role": "assistant", "content": draft},
				"finish_reason": "stop",
			}},
		})
	})

	srv := &http.Server{Addr: *host + ":" + strconv.Itoa(*port), Handler: mux}
	go func() {
		_ = srv.ListenAndServe()
	}()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, os.Interrupt)
	<-sig
	_ = srv.Close()
}
