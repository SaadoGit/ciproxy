// Package registry builds the configured providers. A new provider type is one
// package under internal/provider plus one case here (DESIGN §3). It lives in
// its own package, not in package provider, because it imports the adapter
// packages and they import provider (decision D7).
package registry

import (
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"time"

	"github.com/ciproxy/ciproxy/internal/config"
	"github.com/ciproxy/ciproxy/internal/fsstore"
	"github.com/ciproxy/ciproxy/internal/provider"
	"github.com/ciproxy/ciproxy/internal/provider/worker"
	"github.com/ciproxy/ciproxy/internal/store"
)

// Deps is what the adapters share with the hub.
type Deps struct {
	Config *config.Config
	Home   string // config home: repos/, logs/, artifacts/
	DB     *store.DB
	Files  *fsstore.Store
	// Redact lists hub-held credential values scrubbed from every log; Build
	// adds the worker tokens it resolves.
	Redact []string
	// Changed wakes the hub's scheduler and long-poll waiters after a commit.
	Changed func()
	Clock   func() time.Time // nil = time.Now
	Log     *slog.Logger     // nil discards
}

// Build returns one provider per config entry, in config order, and the
// handler of the worker routes (nil when no worker is configured).
func Build(d Deps) ([]provider.Provider, http.Handler, error) {
	cfg := d.Config
	tokens := map[string]string{}
	for _, e := range cfg.Providers {
		if e.Type != config.TypeWorker {
			continue
		}
		tok, err := cfg.Resolve(e.Token)
		if err != nil {
			return nil, nil, fmt.Errorf("providers[%s].token: %w", e.ID, err)
		}
		if other, dup := tokens[tok]; dup {
			return nil, nil, fmt.Errorf("providers[%s].token: same token as %s", e.ID, other)
		}
		tokens[tok] = e.ID
	}

	var srv *worker.Server
	if len(tokens) > 0 {
		redact := append([]string(nil), d.Redact...)
		for tok := range tokens {
			redact = append(redact, tok)
		}
		srv = worker.NewServer(worker.Options{
			DB:        d.DB,
			Files:     d.Files,
			ReposDir:  filepath.Join(d.Home, "repos"),
			Tokens:    tokens,
			Secret:    func(name string) (string, error) { return resolveSecret(cfg, name) },
			Redact:    redact,
			Retention: cfg.Retention,
			Clock:     d.Clock,
			Changed:   d.Changed,
			Log:       d.Log,
		})
	}

	var out []provider.Provider
	for _, e := range cfg.Providers {
		switch e.Type {
		case config.TypeWorker:
			out = append(out, srv.Provider(e))
		default:
			// github-actions, xcode-cloud and codemagic arrive in M3.
			return nil, nil, fmt.Errorf("providers[%s]: type %q is not implemented yet", e.ID, e.Type)
		}
	}
	if srv == nil {
		return out, nil, nil
	}
	return out, srv.Handler(), nil
}

// resolveSecret resolves a job secret declared in hub config by name.
func resolveSecret(cfg *config.Config, name string) (string, error) {
	s, ok := cfg.Secrets[name]
	if !ok {
		return "", fmt.Errorf("secret %s is not defined in hub config", name)
	}
	return cfg.Resolve(s.Source)
}
