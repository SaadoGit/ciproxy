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

	"github.com/SaadoGit/ciproxy/internal/config"
	"github.com/SaadoGit/ciproxy/internal/fsstore"
	"github.com/SaadoGit/ciproxy/internal/power"
	"github.com/SaadoGit/ciproxy/internal/provider"
	"github.com/SaadoGit/ciproxy/internal/provider/codemagic"
	"github.com/SaadoGit/ciproxy/internal/provider/githubactions"
	"github.com/SaadoGit/ciproxy/internal/provider/worker"
	"github.com/SaadoGit/ciproxy/internal/provider/xcodecloud"
	"github.com/SaadoGit/ciproxy/internal/store"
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
// handler of the worker routes.
func Build(d Deps) ([]provider.Provider, http.Handler, error) {
	out, srv, err := BuildServer(d)
	if err != nil {
		return nil, nil, err
	}
	return out, srv.Handler(), nil
}

// BuildServer returns one provider per config entry, in config order, and the
// worker.Server backing both static and dynamically registered workers (R6-8).
// A *worker.Server is always constructed even when config.yaml has no static
// worker entries so POST /v1/providers can register workers live.
func BuildServer(d Deps) ([]provider.Provider, *worker.Server, error) {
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

	redact := append([]string(nil), d.Redact...)
	for tok := range tokens {
		redact = append(redact, tok)
	}
	srv := worker.NewServer(worker.Options{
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

	var out []provider.Provider
	for _, e := range cfg.Providers {
		switch e.Type {
		case config.TypeWorker:
			out = append(out, srv.Provider(e))
		case config.TypeGitHubActions:
			p, err := githubactions.New(e, githubactions.Options{Resolve: cfg.Resolve, Clock: d.Clock})
			if err != nil {
				return nil, nil, fmt.Errorf("providers[%s]: %w", e.ID, err)
			}
			out = append(out, p)
		case config.TypeXcodeCloud:
			p, err := xcodecloud.New(e, xcodecloud.Options{Resolve: cfg.Resolve, Clock: d.Clock})
			if err != nil {
				return nil, nil, fmt.Errorf("providers[%s]: %w", e.ID, err)
			}
			out = append(out, p)
		case config.TypeCodemagic:
			p, err := codemagic.New(e, codemagic.Options{Resolve: cfg.Resolve, Clock: d.Clock, MaxArtifactMB: cfg.Limits.ArtifactMaxMB})
			if err != nil {
				return nil, nil, fmt.Errorf("providers[%s]: %w", e.ID, err)
			}
			out = append(out, p)
		default: // config validation already refuses any other type
			return nil, nil, fmt.Errorf("providers[%s]: unknown type %q", e.ID, e.Type)
		}
	}
	return out, srv, nil
}

// Credentials resolves every credential the hub holds for providers and
// remotes: worker and hosted provider tokens, the Xcode Cloud key material and
// each project's publication token. The hub scrubs all of them from every log
// and stored error text, hosted output included (§6.3).
func Credentials(cfg *config.Config) ([]string, error) {
	var out []string
	add := func(field, ref string) error {
		if ref == "" {
			return nil
		}
		v, err := cfg.Resolve(ref)
		if err != nil {
			return fmt.Errorf("%s: %w", field, err)
		}
		out = append(out, v)
		return nil
	}
	for _, e := range cfg.Providers {
		for field, ref := range map[string]string{"token": e.Token, "key_id": e.KeyID, "issuer_id": e.IssuerID, "private_key": e.PrivateKey} {
			if err := add(fmt.Sprintf("providers[%s].%s", e.ID, field), ref); err != nil {
				return nil, err
			}
		}
		if e.Power != nil {
			for field, ref := range map[string]string{"api_token": e.Power.APIToken, "tailscale_auth_key": e.Power.TailscaleAuthKey} {
				if err := add(fmt.Sprintf("providers[%s].power.%s", e.ID, field), ref); err != nil {
					return nil, err
				}
			}
		}
	}
	for name, p := range cfg.Projects {
		if err := add("projects."+name+".remote.token", p.Remote.Token); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// resolveSecret resolves a job secret declared in hub config by name.
func resolveSecret(cfg *config.Config, name string) (string, error) {
	s, ok := cfg.Secrets[name]
	if !ok {
		return "", fmt.Errorf("secret %s is not defined in hub config", name)
	}
	return cfg.Resolve(s.Source)
}

// BuildPower constructs a power.Controller for every worker provider with a
// configured power block (R6-4, R6-8).
func BuildPower(cfg *config.Config) (map[string]power.Controller, error) {
	return BuildPowerWith(cfg, cfg.Client.Hub, cfg.Client.BackupHub)
}

// BuildPowerWith constructs a power.Controller for every worker provider with a
// configured power block, passing hub URLs and secret resolvers for cloud REST
// and ephemeral cloud-init drivers (R6-8).
func BuildPowerWith(cfg *config.Config, hubURL, backupHubURL string) (map[string]power.Controller, error) {
	out := map[string]power.Controller{}
	for _, e := range cfg.Providers {
		if e.Power == nil {
			continue
		}
		tokRef := e.Token
		opt := power.Options{
			WorkerID:     e.ID,
			Resolve:      cfg.Resolve,
			WorkerToken:  func() (string, error) { return cfg.Resolve(tokRef) },
			HubURL:       hubURL,
			BackupHubURL: backupHubURL,
		}
		ctrl, err := power.NewWith(*e.Power, opt)
		if err != nil {
			return nil, fmt.Errorf("providers[%s].power: %w", e.ID, err)
		}
		out[e.ID] = ctrl
	}
	return out, nil
}
