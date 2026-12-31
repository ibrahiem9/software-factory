// Command fake-slack runs the local ApprovalChannel substitute: a Slack-Web-
// API-shaped HTTP service that accepts chat.postMessage, exposes /api/messages
// for smoke assertions, and serves a web TUI where the operator resolves
// pending approvals — each click forwards a Slack block_actions payload into
// the orchestrator's /slack/interactive. See local-setup-plan.md
// §"Substitution-seam mapping" ApprovalChannel row (objective A14, #31).
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/ibrahiem9/software-factory-public/internal/fakeslack"
)

const defaultListenAddr = ":13000"

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "fake-slack: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))

	listenAddr := orDefault(os.Getenv("FAKE_SLACK_LISTEN_ADDR"), defaultListenAddr)
	// Where TUI button clicks forward the Slack interactive callback. Empty is
	// valid (forwarding disabled) but the deployment always sets it.
	interactiveURL := os.Getenv("ORCHESTRATOR_INTERACTIVE_URL")
	// The signing secret VALUE (vs the name in config.SlackSigningSecret), seeded
	// by seed-secrets.sh from SLACK_SIGNING_SECRET. Empty → unsigned (local).
	signingSecret := os.Getenv("SLACK_SIGNING_SECRET_VALUE")

	svc := fakeslack.New(log, interactiveURL, signingSecret)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	httpSrv := &http.Server{
		Addr:              listenAddr,
		Handler:           svc.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutCtx)
	}()

	log.Info("fake-slack listening", "addr", listenAddr, "interactive_url", interactiveURL, "signed", signingSecret != "")
	if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("http server: %w", err)
	}
	return nil
}

func orDefault(v, def string) string {
	if v == "" {
		return def
	}
	return v
}
