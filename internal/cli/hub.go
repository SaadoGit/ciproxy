// Package cli holds one file per ciproxy subcommand.
package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sync/atomic"
	"syscall"

	"github.com/SaadoGit/ciproxy/internal/config"
	"github.com/SaadoGit/ciproxy/internal/fsstore"
	"github.com/SaadoGit/ciproxy/internal/hub"
	"github.com/SaadoGit/ciproxy/internal/provider/registry"
	"github.com/SaadoGit/ciproxy/internal/store"
)

// Exit codes of `ciproxy hub`.
const (
	hubExitUsage = 64 // bad flags or config
	hubExitFail  = 1  // the hub could not start or stopped on an error
)

// Hub is `ciproxy hub --config PATH`: it serves the control plane until
// SIGINT or SIGTERM, then shuts down gracefully.
func Hub(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("hub", flag.ContinueOnError)
	fs.SetOutput(stderr)
	home := config.Home()
	cfgPath := fs.String("config", filepath.Join(home, "config.yaml"), "hub config file")
	if err := fs.Parse(args); err != nil {
		return hubExitUsage
	}
	if fs.NArg() > 0 {
		fmt.Fprintln(stderr, "ciproxy hub: unexpected arguments")
		return hubExitUsage
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		fmt.Fprintf(stderr, "ciproxy hub: %v\n", err)
		return hubExitUsage
	}
	var clients []hub.Client
	for _, c := range cfg.Hub.Clients {
		tok, err := cfg.Resolve(c.Token) // its error never carries the value
		if err != nil {
			fmt.Fprintf(stderr, "ciproxy hub: client %s: %v\n", c.Name, err)
			return hubExitUsage
		}
		clients = append(clients, hub.Client{Name: c.Name, Token: tok})
	}
	if err := serveHub(cfg, home, clients, stdout, stderr); err != nil {
		fmt.Fprintf(stderr, "ciproxy hub: %v\n", err)
		return hubExitFail
	}
	return 0
}

func serveHub(cfg *config.Config, home string, clients []hub.Client, stdout, stderr io.Writer) (err error) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := os.MkdirAll(home, 0o700); err != nil {
		return err
	}
	db, err := store.Open(filepath.Join(home, "ciproxy.db"))
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	files, err := fsstore.Open(home, fsstore.Options{ArtifactMaxBytes: int64(cfg.Limits.ArtifactMaxMB) << 20})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, files.Close()) }()

	var self atomic.Pointer[hub.Hub]
	changed := func() {
		if h := self.Load(); h != nil {
			h.Changed()
		}
	}
	logf := func(format string, a ...any) { fmt.Fprintf(stderr, format+"\n", a...) }
	// Every hub-held credential (client tokens, provider and worker tokens,
	// remote tokens) is scrubbed from every log and stored error text (§6.3).
	// Secrets are resolved once at start (a value under 6 bytes or a missing
	// one fails here, not when the first job that declares it is leased).
	if err := cfg.ValidateSecrets(); err != nil {
		return err
	}
	creds, err := registry.Credentials(cfg)
	if err != nil {
		return err
	}
	var redact []string
	for _, c := range clients {
		redact = append(redact, c.Token)
	}
	redact = append(redact, creds...)
	providers, workerServer, err := registry.BuildServer(registry.Deps{Config: cfg, Home: home, DB: db, Files: files,
		Redact: redact, Changed: changed, Log: slog.New(slog.NewTextHandler(stderr, nil))})
	if err != nil {
		return err
	}
	powerCtrls, err := registry.BuildPowerWith(cfg, cfg.Client.Hub, cfg.Client.BackupHub)
	if err != nil {
		return err
	}
	h, err := hub.New(hub.Options{Config: cfg, Home: home, DB: db, Files: files, Clients: clients,
		Redact: redact, Providers: providers, Power: powerCtrls, WorkerServer: workerServer,
		Logf: logf})
	if err != nil {
		return err
	}
	self.Store(h)
	defer func() { err = errors.Join(err, h.Close()) }()
	if err := h.Start(); err != nil {
		return err
	}
	ln, err := net.Listen("tcp", cfg.Hub.Listen)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "ciproxy hub listening on %s\n", ln.Addr())
	if err := h.Serve(ctx, ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
