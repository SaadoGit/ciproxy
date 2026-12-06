package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"

	"github.com/SaadoGit/ciproxy/internal/config"
	"github.com/SaadoGit/ciproxy/internal/provider"
	"github.com/SaadoGit/ciproxy/internal/store"
	"github.com/SaadoGit/ciproxy/internal/wire"
)

// detailTimeout is the err_msg of an attempt whose job hit its timeout, and
// the Progress.Detail Poll reports for it (§3 "current step, or timeout").
const detailTimeout = "timeout"

// Adapter is the `worker` provider.Provider for one config entry: one
// provider, one machine (§7.1). It holds its Info and the Server, nothing
// else; every answer comes from SQLite or from the attempt's files.
type Adapter struct {
	s    *Server
	info provider.Info
}

var _ provider.Provider = (*Adapter)(nil)

// Provider returns the adapter for one worker entry of the config. Trust and
// priority come from the config entry only, never from the worker (§2.2).
func (s *Server) Provider(entry config.Provider) *Adapter {
	return &Adapter{s: s, info: provider.Info{
		ID:       entry.ID,
		Type:     config.TypeWorker,
		Trust:    provider.Trust(config.TrustRank(entry.Trust)),
		Priority: entry.Priority,
		Ref:      provider.RefNone,
		Logs:     provider.LogPush,
	}}
}

// Info returns the static Info.
func (p *Adapter) Info() provider.Info { return p.info }

// Probe builds the Status from the workers row the last sync wrote. A
// worker that never synced reports no platform, so it is no candidate yet.
func (p *Adapter) Probe(ctx context.Context) (provider.Status, error) {
	wk, err := p.s.opt.DB.GetWorker(ctx, p.info.ID)
	if errors.Is(err, store.ErrNotFound) {
		return provider.Status{Detail: []string{"no sync yet"}}, nil
	}
	if err != nil {
		return provider.Status{}, err
	}
	st := provider.Status{
		Docker:     wk.Caps.Docker,
		Tags:       slices.Clone(wk.Caps.Tags),
		SlotsTotal: wk.Caps.Slots,
		Load:       min(max(wk.Load.CPU, 0), 1),
		Detail: []string{
			fmt.Sprintf("version %s, session %d", wk.Version, wk.SessionEpoch),
			fmt.Sprintf("last seen %s, accepting %t", wk.LastSeenAt.UTC().Format("2006-01-02T15:04:05Z"), wk.Load.Accepting),
		},
	}
	if wk.Caps.OS != "" && wk.Caps.Arch != "" {
		st.Platforms = []provider.Platform{{OS: wk.Caps.OS, Arch: wk.Caps.Arch}}
	}
	if wk.Load.Accepting {
		live, err := p.s.opt.DB.LiveAttemptCounts(ctx)
		if err != nil {
			return provider.Status{}, err
		}
		st.SlotsFree = max(wk.Caps.Slots-live[p.info.ID], 0)
	}
	return st, nil
}

// Dispatch returns at once with the attempt ID as handle. The claim has
// already committed the assignment; Dispatch only wakes the worker's held
// sync so the reply carries it now.
func (p *Adapter) Dispatch(ctx context.Context, req provider.DispatchRequest) (provider.Handle, error) {
	if err := ctx.Err(); err != nil {
		return provider.Handle{}, err
	}
	p.s.wake(p.info.ID)
	return provider.Handle{ExternalID: req.AttemptID}, nil
}

// Reconcile returns the attempt's own handle when the attempt is this
// provider's: a claimed lease is the build, so there is nothing else to find.
func (p *Adapter) Reconcile(ctx context.Context, req provider.DispatchRequest) ([]provider.Handle, error) {
	d, err := p.s.opt.DB.GetAttempt(ctx, req.AttemptID)
	if errors.Is(err, store.ErrNotFound) || (err == nil && d.Attempt.ProviderID != p.info.ID) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return []provider.Handle{{ExternalID: d.Attempt.ID}}, nil
}

// Poll reads the attempt row: live and not yet started is queued, started
// is running, and a terminal attempt reports its phase, exit code and times.
func (p *Adapter) Poll(ctx context.Context, h provider.Handle) (provider.Progress, error) {
	a, err := p.attempt(ctx, h)
	if err != nil {
		return provider.Progress{}, err
	}
	unbilled := 0.0
	pr := provider.Progress{StartedAt: a.StartedAt, BilledMinutes: &unbilled}
	switch a.State {
	case wire.AttemptDispatching, wire.AttemptRunning:
		pr.Phase = provider.PhaseQueued
		if !a.StartedAt.IsZero() {
			pr.Phase = provider.PhaseRunning
		}
		return pr, nil
	case wire.AttemptPassed:
		pr.Phase = provider.PhasePassed
	case wire.AttemptFailed:
		pr.Phase = provider.PhaseFailed
	case wire.AttemptCanceled:
		pr.Phase = provider.PhaseCanceled
	default: // infra_error, lost, unknown
		pr.Phase = provider.PhaseInfraError
		pr.Detail = string(a.State)
	}
	if a.ErrMsg == detailTimeout {
		pr.Detail = detailTimeout
	}
	pr.ExitCode, pr.FinishedAt = a.ExitCode, a.FinishedAt
	return pr, nil
}

// StreamLogs is never called: the worker pushes its log (LogPush).
func (p *Adapter) StreamLogs(context.Context, provider.Handle, io.Writer) error {
	return provider.ErrUnsupported
}

// Cancel returns nil: the cancel reaches the worker in a sync reply, derived
// from cancel_requested_at, which has committed before the hub calls Cancel.
// It wakes the held sync so that reply goes out now.
func (p *Adapter) Cancel(ctx context.Context, h provider.Handle) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p.s.wake(p.info.ID)
	return nil
}

// FetchArtifacts reports what the worker uploaded into the attempt's
// directory and places a copy of each file under dir. Each copy goes through
// a temporary name and a rename, so a dir that is the attempt's own
// directory is rewritten in place, never truncated.
func (p *Adapter) FetchArtifacts(ctx context.Context, h provider.Handle, dir string) ([]provider.Artifact, error) {
	a, err := p.attempt(ctx, h)
	if err != nil {
		return nil, err
	}
	files, err := p.s.opt.Files.ListArtifacts(a.ID)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	out := make([]provider.Artifact, 0, len(files))
	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		n, err := p.copyArtifact(root, dir, a.ID, f.Path)
		if err != nil {
			return nil, fmt.Errorf("worker: artifact %s: %w", f.Path, err)
		}
		out = append(out, provider.Artifact{Name: f.Path, Size: n})
	}
	return out, nil
}

func (p *Adapter) copyArtifact(root *os.Root, dir, attempt, rel string) (int64, error) {
	src, err := p.s.opt.Files.OpenArtifact(attempt, rel)
	if err != nil {
		return 0, err
	}
	defer src.Close()
	sub := path.Dir(rel)
	if sub != "." {
		if err := root.MkdirAll(sub, 0o700); err != nil {
			return 0, err
		}
	}
	// The temporary file is created beside its target (a unique name, so it
	// never collides with an artifact) and renamed through the root.
	tmp, err := os.CreateTemp(filepath.Join(dir, filepath.FromSlash(sub)), ".ciproxy-copy-*")
	if err != nil {
		return 0, err
	}
	tmpRel := path.Join(sub, filepath.Base(tmp.Name()))
	n, err := io.Copy(tmp, src)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = src.Close()
	}
	if err == nil {
		err = root.Rename(tmpRel, rel)
	}
	if err != nil {
		_ = root.Remove(tmpRel)
		return 0, err
	}
	return n, nil
}

// attempt reads the handle's attempt; one of another provider does not exist.
func (p *Adapter) attempt(ctx context.Context, h provider.Handle) (store.Attempt, error) {
	d, err := p.s.opt.DB.GetAttempt(ctx, h.ExternalID)
	if errors.Is(err, store.ErrNotFound) || (err == nil && d.Attempt.ProviderID != p.info.ID) {
		return store.Attempt{}, provider.ErrNotFound
	}
	if err != nil {
		return store.Attempt{}, err
	}
	return d.Attempt, nil
}
