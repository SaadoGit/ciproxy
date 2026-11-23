// Package cli holds one file per ciproxy subcommand.
package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sync/atomic"
	"syscall"

	"github.com/ciproxy/ciproxy/internal/config"
	"github.com/ciproxy/ciproxy/internal/fsstore"
	"github.com/ciproxy/ciproxy/internal/hub"
	"github.com/ciproxy/ciproxy/internal/provider"
	"github.com/ciproxy/ciproxy/internal/store"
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
	var tokens []string
	for _, c := range cfg.Hub.Clients {
		tok, err := cfg.Resolve(c.Token) // its error never carries the value
		if err != nil {
			fmt.Fprintf(stderr, "ciproxy hub: client %s: %v\n", c.Name, err)
			return hubExitUsage
		}
		tokens = append(tokens, tok)
	}
	if err := serveHub(cfg, home, tokens, stdout, stderr); err != nil {
		fmt.Fprintf(stderr, "ciproxy hub: %v\n", err)
		return hubExitFail
	}
	return 0
}

// hubDeps is what provider construction may use: the hub's database and
// files, and Changed, which wakes the scheduler and the long-poll waiters
// after a commit made outside the hub (the worker handler).
type hubDeps struct {
	DB      *store.DB
	Files   *fsstore.Store
	Changed func()
}

// buildProviders is the seam the orchestrator replaces at merge with the
// provider registry and the worker protocol handler (U1.9). Until then the
// hub runs with no provider: runs queue and end no_provider.
func buildProviders(cfg *config.Config, deps hubDeps) ([]provider.Provider, http.Handler, error) {
	_, _ = cfg, deps
	return nil, nil, nil
}

func serveHub(cfg *config.Config, home string, tokens []string, stdout, stderr io.Writer) (err error) {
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
	providers, workerHandler, err := buildProviders(cfg, hubDeps{DB: db, Files: files, Changed: changed})
	if err != nil {
		return err
	}
	h, err := hub.New(hub.Options{Config: cfg, Home: home, DB: db, Files: files, ClientTokens: tokens,
		Providers: providers, WorkerHandler: workerHandler,
		Logf: func(format string, a ...any) { fmt.Fprintf(stderr, format+"\n", a...) }})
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
