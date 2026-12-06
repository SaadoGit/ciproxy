// Package mock is a scriptable provider.Provider for the hub's tests and the
// providertest conformance suite. It is a test double, not a provider type:
// no production package imports it and the registry does not list it.
//
// The package has two halves. Vendor is the simulated CI service: it owns every
// build, the scripts and the fault counters. Provider is the adapter: it holds
// only its configuration and a pointer to the Vendor, starts no goroutines, and
// keeps whatever it needs to find a build again in Handle.Data. A fresh
// Provider over the same Vendor is therefore a restarted hub that sees the same
// builds.
package mock

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"

	"github.com/SaadoGit/ciproxy/internal/provider"
)

// Config configures a Provider.
type Config struct {
	Info   provider.Info   // empty ID and Type default to "mock"
	Status provider.Status // what Probe reports
	Vendor *Vendor         // shared between Providers to simulate a restart; nil = a new Vendor on the real clock
}

// Provider is the mock adapter. Build one with New.
type Provider struct {
	info   provider.Info
	status provider.Status
	v      *Vendor
}

var _ provider.Provider = (*Provider)(nil)

// New returns a Provider over cfg.Vendor.
func New(cfg Config) *Provider {
	if cfg.Info.ID == "" {
		cfg.Info.ID = "mock"
	}
	if cfg.Info.Type == "" {
		cfg.Info.Type = "mock"
	}
	if cfg.Vendor == nil {
		cfg.Vendor = NewVendor(nil)
	}
	return &Provider{info: cfg.Info, status: cfg.Status, v: cfg.Vendor}
}

// Vendor returns the simulated service behind p.
func (p *Provider) Vendor() *Vendor { return p.v }

// Info returns the configured Info.
func (p *Provider) Info() provider.Info { return p.info }

// Probe returns a copy of the configured Status.
func (p *Provider) Probe(ctx context.Context) (provider.Status, error) {
	if err := ctx.Err(); err != nil {
		return provider.Status{}, err
	}
	s := p.status
	s.Platforms, s.Tags, s.Jobs, s.Detail = slices.Clone(s.Platforms), slices.Clone(s.Tags), slices.Clone(s.Jobs), slices.Clone(s.Detail)
	return s, nil
}

// Dispatch creates a build at the vendor, unless the script says otherwise.
func (p *Provider) Dispatch(ctx context.Context, req provider.DispatchRequest) (provider.Handle, error) {
	if err := ctx.Err(); err != nil {
		return provider.Handle{}, err
	}
	return p.v.dispatch(req)
}

// Reconcile lists candidate builds and never creates one.
func (p *Provider) Reconcile(ctx context.Context, req provider.DispatchRequest) ([]provider.Handle, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return p.v.reconcile(req)
}

// Poll reports the build's phase on the vendor's clock.
func (p *Provider) Poll(ctx context.Context, h provider.Handle) (provider.Progress, error) {
	if err := ctx.Err(); err != nil {
		return provider.Progress{}, err
	}
	return p.v.poll(h)
}

// StreamLogs writes the scripted log. LogPush providers write it themselves,
// so they report ErrUnsupported; LogAfter requires a terminal build.
func (p *Provider) StreamLogs(ctx context.Context, h provider.Handle, w io.Writer) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if p.info.Logs == provider.LogPush {
		return provider.ErrUnsupported
	}
	log, err := p.v.log(h, p.info.Logs == provider.LogAfter)
	if err != nil {
		return err
	}
	_, err = w.Write(log)
	return err
}

// Cancel asks the vendor to cancel the build; polling continues until it is terminal.
func (p *Provider) Cancel(ctx context.Context, h provider.Handle) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return p.v.cancel(h)
}

// FetchArtifacts writes the scripted files of a terminal build under dir.
func (p *Provider) FetchArtifacts(ctx context.Context, h provider.Handle, dir string) ([]provider.Artifact, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	files, err := p.v.artifacts(h)
	if err != nil {
		return nil, err
	}
	var out []provider.Artifact
	for _, f := range files {
		if !filepath.IsLocal(f.Name) {
			return nil, fmt.Errorf("mock: artifact name %q is not local", f.Name)
		}
		dst := filepath.Join(dir, f.Name)
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return nil, err
		}
		if err := os.WriteFile(dst, f.Data, 0o644); err != nil {
			return nil, err
		}
		out = append(out, provider.Artifact{Name: f.Name, Size: int64(len(f.Data))})
	}
	return out, nil
}
