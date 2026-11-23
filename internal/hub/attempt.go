package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ciproxy/ciproxy/internal/fsstore"
	"github.com/ciproxy/ciproxy/internal/provider"
	"github.com/ciproxy/ciproxy/internal/quota"
	"github.com/ciproxy/ciproxy/internal/scrub"
	"github.com/ciproxy/ciproxy/internal/store"
	"github.com/ciproxy/ciproxy/internal/wire"
)

// Timing of the attempt runner (§3.1, §3.3, §5.2 Timeout).
const (
	pollFirst      = 5 * time.Second
	pollMax        = 30 * time.Second
	reconcileFirst = 2 * time.Second
	reconcileMax   = 10 * time.Second
	reconcileFor   = 2 * time.Minute
	lostAfter      = 30 * time.Minute // unreachable for timeout + this ⇒ lost
	backstopAfter  = 60 * time.Second // cancel at started_at + timeout + this
	fetchTries     = 5
)

// runner drives one attempt. It is the only caller of adapters (§3.1); it
// holds the handle in memory only after the store persisted it.
type runner struct {
	h    *Hub
	p    provider.Provider
	info provider.Info
	d    store.AttemptDetail
	req  provider.DispatchRequest
}

func (h *Hub) runAttempt(ctx context.Context, d store.AttemptDetail, fresh bool) {
	p := h.providers[d.Attempt.ProviderID]
	if p == nil {
		h.logf("hub: attempt %s: provider %s is not configured; left live", d.Attempt.ID, d.Attempt.ProviderID)
		return
	}
	os, arch, _ := strings.Cut(d.Attempt.Platform, "/")
	r := &runner{h: h, p: p, info: p.Info(), d: d, req: provider.DispatchRequest{
		AttemptID: d.Attempt.ID, RunID: d.Run.ID, Project: d.Run.Project, Job: d.Leg.JobSpec,
		Platform: provider.Platform{OS: os, Arch: arch}, Commit: d.Run.CommitSHA,
		CreatedAt: d.Attempt.CreatedAt, Timeout: jobTimeout(d.Leg.JobSpec),
	}}
	r.run(ctx, fresh)
}

func (r *runner) run(ctx context.Context, fresh bool) {
	a, live, err := r.reload(ctx)
	if err != nil || !live {
		return
	}
	var hd provider.Handle
	ok := true
	switch {
	case a.State == wire.AttemptRunning:
		hd = provider.Handle{ExternalID: a.ExternalID, URL: a.ExternalURL, Data: a.HandleData}
	case fresh && !a.CancelRequestedAt.IsZero(): // canceled before anything was sent
		r.finalize(ctx, store.Finalize{State: wire.AttemptCanceled})
		return
	case fresh:
		hd, ok = r.dispatch(ctx)
	default: // found dispatching at restart: the first dispatch may have landed (§3.3)
		hd, ok = r.reconcile(ctx)
	}
	if !ok {
		return
	}
	prog, mismatch, ok := r.poll(ctx, hd)
	if ok {
		r.finish(ctx, hd, prog, mismatch)
	}
}

// reload reads the attempt row; live = still dispatching or running.
func (r *runner) reload(ctx context.Context) (store.Attempt, bool, error) {
	d, err := r.h.db.GetAttempt(ctx, r.req.AttemptID)
	if err != nil {
		if ctx.Err() == nil {
			r.h.logf("hub: attempt %s: %v", r.req.AttemptID, err)
		}
		return store.Attempt{}, false, err
	}
	return d.Attempt, d.Attempt.Live(), nil
}

func (r *runner) dispatch(ctx context.Context) (provider.Handle, bool) {
	hd, err := r.p.Dispatch(ctx, r.req)
	if ctx.Err() != nil {
		return hd, false // stopping: the next start reconciles the dispatching row
	}
	if err == nil {
		return r.adopt(ctx, hd)
	}
	var pe *provider.Error
	if errors.As(err, &pe) && pe.Definite { // nothing was created (§3.3)
		r.h.recordFailure(ctx, r.d.Attempt.ProviderID, err, false)
		r.finalize(ctx, store.Finalize{State: wire.AttemptInfraError, ErrClass: wire.ErrClass(pe.Class),
			ErrMsg: r.h.scrubText(err.Error())})
		return hd, false
	}
	r.h.logf("hub: attempt %s: ambiguous dispatch: %s", r.req.AttemptID, r.h.scrubText(err.Error()))
	return r.reconcile(ctx)
}

// adopt persists the handle (MarkDispatched); polling starts only after it.
// ErrStale means another path moved the attempt on first (a worker sync can
// deliver the lease and its result can finalize the attempt before this
// commit): re-read it, poll the stored handle if it is running, else done.
// Never an error, never a redispatch.
func (r *runner) adopt(ctx context.Context, hd provider.Handle) (provider.Handle, bool) {
	now := r.h.clock.Now()
	err := r.h.db.MarkDispatched(ctx, r.req.AttemptID, store.Dispatched{ExternalID: hd.ExternalID, URL: hd.URL, Data: hd.Data}, now)
	if r.h.commit("mark dispatched "+r.req.AttemptID, err) {
		_ = r.h.db.RecordProviderSuccess(ctx, r.d.Attempt.ProviderID, now)
		return hd, true
	}
	if !errors.Is(err, store.ErrStale) {
		return hd, false // the next start reconciles the dispatching row
	}
	a, live, err := r.reload(ctx)
	if err != nil || !live || a.State != wire.AttemptRunning {
		return hd, false
	}
	return provider.Handle{ExternalID: a.ExternalID, URL: a.ExternalURL, Data: a.HandleData}, true
}

// reconcile applies the one rule of §3.3: exactly one candidate is adopted,
// none after the window is a transient infra_error, several or
// ErrUnsupported is unknown. It never dispatches.
func (r *runner) reconcile(ctx context.Context) (provider.Handle, bool) {
	start, wait := r.h.clock.Now(), reconcileFirst
	for {
		hs, err := r.p.Reconcile(ctx, r.req)
		switch {
		case ctx.Err() != nil:
			return provider.Handle{}, false
		case errors.Is(err, provider.ErrUnsupported):
			r.finalize(ctx, store.Finalize{State: wire.AttemptUnknown, ErrMsg: "reconcile unsupported: dispatch outcome unknown"})
			return provider.Handle{}, false
		case err != nil:
			r.h.recordFailure(ctx, r.d.Attempt.ProviderID, err, false)
		default:
			hs, err = r.dropForeign(ctx, hs)
			if err != nil {
				break
			}
			switch len(hs) {
			case 0:
			case 1:
				return r.adopt(ctx, hs[0])
			default:
				ids := make([]string, len(hs))
				for i, c := range hs {
					ids[i] = c.ExternalID
				}
				r.finalize(ctx, store.Finalize{State: wire.AttemptUnknown,
					ErrMsg: r.h.scrubText(fmt.Sprintf("%d candidate builds: %s", len(hs), strings.Join(ids, ", ")))})
				return provider.Handle{}, false
			}
		}
		if r.h.clock.Now().Sub(start) >= reconcileFor {
			msg := "no build found within the reconcile window"
			r.h.recordFailure(ctx, r.d.Attempt.ProviderID, &provider.Error{Class: provider.ClassTransient, Err: errors.New(msg)}, false)
			r.finalize(ctx, store.Finalize{State: wire.AttemptInfraError, ErrClass: wire.ErrClassTransient, ErrMsg: msg})
			return provider.Handle{}, false
		}
		if !r.h.sleep(ctx, wait) {
			return provider.Handle{}, false
		}
		wait = min(2*wait, reconcileMax)
	}
}

// dropForeign removes candidates whose ExternalID another attempt owns (§3.3).
//
// INTERIM (U1.8): the store has no lookup of attempts by external_id, so the
// owners are collected from the live attempts of the provider and from every
// attempt of the runs that were active at or after this attempt's creation
// (a build created inside the window belongs to such a run), among the newest
// ownerScanRuns runs. The exact read is a store addition requested from the
// orchestrator.
func (r *runner) dropForeign(ctx context.Context, hs []provider.Handle) ([]provider.Handle, error) {
	owner := map[string]string{}
	pid := r.d.Attempt.ProviderID
	live, err := r.h.db.LiveAttempts(ctx, pid)
	if err != nil {
		return nil, err
	}
	for _, d := range live {
		owner[d.Attempt.ExternalID] = d.Attempt.ID
	}
	runs, err := r.h.db.ListRuns(ctx, ownerScanRuns)
	if err != nil {
		return nil, err
	}
	since := r.req.CreatedAt.Add(-time.Minute)
	for _, run := range runs {
		if run.State != wire.RunActive && run.FinishedAt.Before(since) {
			continue
		}
		rd, err := r.h.db.GetRun(ctx, run.ID)
		if err != nil {
			return nil, err
		}
		for _, a := range rd.Attempts {
			if a.ProviderID == pid && a.ExternalID != "" {
				owner[a.ExternalID] = a.ID
			}
		}
	}
	var out []provider.Handle
	for _, c := range hs {
		if o, ok := owner[c.ExternalID]; !ok || o == r.req.AttemptID {
			out = append(out, c)
		}
	}
	return out, nil
}

const ownerScanRuns = 500

// poll polls until the vendor run is terminal (§3.1 steps 2–4). ok = false:
// the hub is stopping, or the attempt was finalized meanwhile (lost, a worker
// result, a lease expiry).
func (r *runner) poll(ctx context.Context, hd provider.Handle) (provider.Progress, bool, bool) {
	id, timeout := r.req.AttemptID, r.req.Timeout
	lastOK, wait := r.h.clock.Now(), pollFirst
	var startedAt time.Time
	cancelSent, mismatch, failing := false, false, false
	for first := true; ; first = false {
		if !first {
			if !r.h.sleep(ctx, wait) {
				return provider.Progress{}, false, false
			}
			wait = min(2*wait, pollMax)
		}
		a, live, err := r.reload(ctx)
		if ctx.Err() != nil || (err == nil && !live) {
			return provider.Progress{}, false, false
		}
		if err != nil {
			continue
		}
		if startedAt.IsZero() {
			startedAt = a.StartedAt
		}
		prog, err := r.p.Poll(ctx, hd)
		now := r.h.clock.Now()
		if err != nil {
			if ctx.Err() != nil {
				return provider.Progress{}, false, false
			}
			failing = true
			r.h.recordFailure(ctx, a.ProviderID, err, false) // stops new dispatches, not this loop
			if now.Sub(lastOK) > timeout+lostAfter {
				r.finalize(ctx, store.Finalize{State: wire.AttemptLost,
					ErrMsg: r.h.scrubText("provider unreachable: " + err.Error())})
				return provider.Progress{}, false, false
			}
			continue
		}
		lastOK = now
		if failing {
			failing = false
			_ = r.h.db.RecordProviderSuccess(ctx, a.ProviderID, now)
		}
		if prog.Phase != provider.PhaseQueued && startedAt.IsZero() {
			startedAt = firstNonZero(prog.StartedAt, now)
			r.h.commit("mark started "+id, r.h.db.MarkStarted(ctx, id, startedAt, now))
		}
		if prog.ObservedCommit != "" && prog.ObservedCommit != r.req.Commit && !mismatch {
			mismatch = true // cancel, keep polling to terminal, then source_mismatch (§3.1 step 3)
			r.h.logf("hub: attempt %s: vendor builds %s, want %s", id, prog.ObservedCommit, r.req.Commit)
		}
		if terminal(prog.Phase) {
			return prog, mismatch, true
		}
		if !startedAt.IsZero() && a.CancelRequestedAt.IsZero() && !now.Before(startedAt.Add(timeout+backstopAfter)) {
			if r.h.commit("timeout backstop "+id, r.h.db.RequestAttemptCancel(ctx, id, now)) {
				a.CancelRequestedAt = now
			}
		}
		if (!a.CancelRequestedAt.IsZero() || mismatch) && !cancelSent { // once; polling goes on (§3.1 step 4)
			err := r.p.Cancel(ctx, hd)
			if cancelSent = err == nil || errors.Is(err, provider.ErrUnsupported); !cancelSent && ctx.Err() == nil {
				r.h.logf("hub: attempt %s: cancel: %s", id, r.h.scrubText(err.Error()))
			}
		}
	}
}

func terminal(p provider.Phase) bool {
	switch p {
	case provider.PhasePassed, provider.PhaseFailed, provider.PhaseCanceled, provider.PhaseInfraError:
		return true
	}
	return false
}

func firstNonZero(ts ...time.Time) time.Time {
	for _, t := range ts {
		if !t.IsZero() {
			return t
		}
	}
	return time.Time{}
}

// finish fetches logs and artifacts from the same handle, resolves the
// outcome and finalizes (§3.1 step 5). A failed download never re-runs the
// job (I5): after fetchTries the attempt keeps its outcome, incomplete.
func (r *runner) finish(ctx context.Context, hd provider.Handle, prog provider.Progress, mismatch bool) {
	a, live, err := r.reload(ctx)
	if err != nil || !live {
		return // finalized elsewhere (a worker result): done
	}
	complete := true
	if r.info.Logs == provider.LogAfter && !a.LogComplete {
		complete = r.retry(ctx, "logs", func() error { return r.fetchLogs(ctx, hd) })
	}
	complete = r.retry(ctx, "artifacts", func() error { return r.fetchArtifacts(ctx, hd) }) && complete
	if ctx.Err() != nil {
		return // stopping: the next start fetches again from the same handle
	}
	f := r.outcome(prog, mismatch)
	f.ArtifactsState = wire.ArtifactsComplete
	if !complete {
		f.ArtifactsState = wire.ArtifactsIncomplete
	}
	r.bill(ctx, &f, prog)
	r.finalize(ctx, f)
}

func (r *runner) retry(ctx context.Context, what string, fn func() error) bool {
	wait := 2 * time.Second
	for try := 1; ; try++ {
		err := fn()
		if err == nil {
			return true
		}
		if ctx.Err() != nil {
			return false
		}
		r.h.logf("hub: attempt %s: %s (try %d/%d): %s", r.req.AttemptID, what, try, fetchTries, r.h.scrubText(err.Error()))
		if try == fetchTries || !r.h.sleep(ctx, wait) {
			return false
		}
		wait = min(2*wait, pollMax)
	}
}

// fetchLogs streams a LogAfter log through the hub redactor with local
// cursors and commits them once, at the end (§5.5). A crash before that
// commit truncates to zero and fetches again from the same handle.
func (r *runner) fetchLogs(ctx context.Context, hd provider.Handle) error {
	id := r.req.AttemptID
	if err := r.h.files.TruncateLog(id, 0); err != nil {
		return err
	}
	s := &logSink{files: r.h.files, id: id, red: r.h.red}
	if err := r.p.StreamLogs(ctx, hd, s); err != nil {
		return err
	}
	cur, err := s.close()
	if err != nil {
		return err
	}
	err = r.h.db.AcceptLog(ctx, store.LogAppend{
		Fence:        store.LeaseFence{AttemptID: id, ProviderID: r.d.Attempt.ProviderID},
		NewRawOffset: cur.RawOffset, NewPublicBytes: cur.PublicBytes, Complete: true,
	})
	if errors.Is(err, store.ErrStale) {
		return nil // no longer live: finalize will be a no-op too
	}
	if err == nil {
		r.h.notify()
	}
	return err
}

// logSink feeds fsstore.ApplyChunk, re-sending the bytes the redactor holds
// back as a possible secret prefix with the next write.
type logSink struct {
	files *fsstore.Store
	id    string
	red   *scrub.Redactor
	cur   fsstore.LogCursors
	held  []byte
}

func (s *logSink) apply(complete bool) error {
	res, err := s.files.ApplyChunk(s.id, s.cur, s.cur.RawOffset, s.held, complete, s.red)
	if err != nil {
		return err
	}
	s.held = append(s.held[:0], s.held[res.NewRawOffset-s.cur.RawOffset:]...)
	s.cur = fsstore.LogCursors{RawOffset: res.NewRawOffset, PublicBytes: res.NewPublicBytes}
	return nil
}

func (s *logSink) Write(p []byte) (int, error) {
	s.held = append(s.held, p...)
	if err := s.apply(false); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (s *logSink) close() (fsstore.LogCursors, error) { return s.cur, s.apply(true) }

// fetchArtifacts downloads into artifacts/<attempt>/. A bundle-less provider
// writes its own files (LogPush: the lease routes), so only a provider the hub
// pulls from gets its directory cleared of a failed try's partial files.
func (r *runner) fetchArtifacts(ctx context.Context, hd provider.Handle) error {
	id := r.req.AttemptID
	if r.info.Logs != provider.LogPush {
		if err := r.h.files.RemoveArtifacts(id); err != nil {
			return err
		}
	}
	dir := filepath.Join(r.h.opt.Home, "artifacts", id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	_, err := r.p.FetchArtifacts(ctx, hd, dir)
	return err
}

// readResult reads ciproxy-result.json from the attempt's directory; nil when
// absent or unreadable.
func (r *runner) readResult() *wire.Result {
	f, err := r.h.files.OpenArtifact(r.req.AttemptID, wire.ResultFile)
	if err != nil {
		return nil
	}
	defer f.Close()
	var res wire.Result
	if json.NewDecoder(io.LimitReader(f, 1<<16)).Decode(&res) != nil {
		return nil
	}
	return &res
}

// outcome resolves the attempt's terminal state in one place (§3.1 step 3,
// §3.2), never from a step name or a process exit code.
func (r *runner) outcome(prog provider.Progress, mismatch bool) store.Finalize {
	f := store.Finalize{StartedAt: prog.StartedAt}
	set := func(s wire.AttemptState, class wire.ErrClass, msg string) store.Finalize {
		f.State, f.ErrClass, f.ErrMsg = s, class, r.h.scrubText(msg)
		return f
	}
	exit := func(code int) { f.ExitCode = &code }
	var res *wire.Result
	if r.info.ResultFile {
		res = r.readResult()
	}
	commit := r.req.Commit
	switch {
	case mismatch:
		return set(wire.AttemptInfraError, wire.ErrClassSourceMismatch, "vendor built "+prog.ObservedCommit+", want "+commit)
	case prog.Phase == provider.PhaseCanceled:
		return set(wire.AttemptCanceled, "", prog.Detail)
	case prog.Phase == provider.PhaseInfraError:
		return set(wire.AttemptInfraError, "", prog.Detail)
	case res != nil && (res.Attempt != r.req.AttemptID || res.ExpectedSHA != commit ||
		(res.ObservedSHA != "" && res.ObservedSHA != commit)):
		return set(wire.AttemptInfraError, wire.ErrClassSourceMismatch,
			fmt.Sprintf("result file names attempt %s, commit %s", res.Attempt, firstNonEmpty(res.ObservedSHA, res.ExpectedSHA)))
	case prog.Phase == provider.PhasePassed:
		exit(0)
		return set(wire.AttemptPassed, "", "")
	case !r.info.ResultFile: // a mapped workflow has no file: failed reports its code, else 1
		exit(1)
		if prog.ExitCode != nil {
			exit(*prog.ExitCode)
		}
		return set(wire.AttemptFailed, "", prog.Detail)
	case res == nil:
		return set(wire.AttemptInfraError, wire.ErrClassSetup, "vendor failed with no result file: checkout or install broke")
	case res.Outcome == wire.OutcomeFailed || res.Outcome == wire.OutcomeTimeout:
		exit(res.ExitCode)
		return set(wire.AttemptFailed, "", string(res.Outcome))
	case res.Outcome == wire.OutcomeSHAMismatch:
		return set(wire.AttemptInfraError, wire.ErrClassSourceMismatch, "result file: sha_mismatch")
	default: // the job passed and a later vendor step failed
		return set(wire.AttemptInfraError, wire.ErrClassSetup, "vendor failed after the job reported "+string(res.Outcome))
	}
}

func firstNonEmpty(s ...string) string {
	for _, v := range s {
		if v != "" {
			return v
		}
	}
	return ""
}

// bill sets billed minutes, the bill period and the cache conditions the hub
// owns (§4.4, §4.5).
func (r *runner) bill(ctx context.Context, f *store.Finalize, prog provider.Progress) {
	now := r.h.clock.Now()
	pid := r.d.Attempt.ProviderID
	c := r.h.pcfg[pid]
	if c != nil && c.Quota != nil {
		p := r.h.quotaPeriod(c, now)
		f.BillPeriod = &p
		w := weightOf(c, r.req.Platform.OS, r.req.Platform.Arch)
		wall := prog.FinishedAt.Sub(prog.StartedAt)
		if prog.StartedAt.IsZero() || prog.FinishedAt.IsZero() {
			wall = 0
		}
		f.BilledMin = quota.Billed(wall, w)
	}
	if prog.BilledMinutes != nil {
		f.BilledMin = *prog.BilledMinutes
	}
	// A mapped provider's green certifies the manifest job only with
	// `equivalent: true` (§4.5).
	f.CacheAllowed = true
	if rows, err := r.h.db.ProviderHealthRows(ctx); err == nil {
		for _, row := range rows {
			var st provider.Status
			if row.ProviderID == pid && json.Unmarshal(row.StatusJSON, &st) == nil && st.Jobs != nil {
				key := r.req.Project + "/" + r.req.Job.Name
				f.CacheAllowed = c != nil && c.Workflows[key].Equivalent
			}
		}
	} else {
		f.CacheAllowed = false
	}
	ret := r.h.cfg.Retention
	keep := min(ret.Cache.Std(), ret.Logs.Std())
	if len(r.req.Job.Artifacts) > 0 {
		keep = min(keep, ret.Artifacts.Std())
	}
	f.CacheExpiresAt = now.Add(keep)
}

// finalize commits the terminal state. ErrStale means the attempt was already
// finalized (a worker result, a lease expiry, a race with cancel): done.
func (r *runner) finalize(ctx context.Context, f store.Finalize) {
	f.AttemptID, f.Now = r.req.AttemptID, r.h.clock.Now()
	r.h.commit("finalize "+f.AttemptID, r.h.db.FinalizeAttempt(ctx, f))
}
