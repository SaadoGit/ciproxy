package hub

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SaadoGit/ciproxy/internal/config"
	"github.com/SaadoGit/ciproxy/internal/provider"
	"github.com/SaadoGit/ciproxy/internal/provider/mock"
	"github.com/SaadoGit/ciproxy/internal/store"
	"github.com/SaadoGit/ciproxy/internal/wire"
)

// A restart resumes polling a running attempt from its persisted handle.
func TestHub_RestartRehydratesLiveAttempts(t *testing.T) {
	h := newHarness(t)
	gha := h.hosted("gha", 50, linux)
	gha.Vendor().SetDefault(mock.Script{Duration: 10 * time.Minute, Log: []byte("done\n")})
	h.start()
	r := h.submit(h.commit(map[string]string{".ciproxy.yaml": fastManifest}), "fast", "main")
	h.until("running", time.Second, h.legState(r, "fast", wire.LegRunning))
	ext := h.attempts(r)[0].ExternalID
	h.restart()
	if run := h.finished(r); run.State != wire.RunPassed {
		t.Fatalf("run: %s", run.State)
	}
	at := h.attempts(r)
	if len(at) != 1 || at[0].ExternalID != ext || gha.Vendor().Builds() != 1 {
		t.Fatalf("attempts %+v, builds %d: the same build must be adopted", at, gha.Vendor().Builds())
	}
	if body, _ := h.log(r, "fast", ""); body != "done\n" {
		t.Fatalf("log %q", body)
	}
}

// hangingDispatch creates the build, then never answers: the reply is lost.
type hangingDispatch struct {
	*mock.Provider
	sent chan struct{}
}

func (p *hangingDispatch) Dispatch(ctx context.Context, req provider.DispatchRequest) (provider.Handle, error) {
	_, _ = p.Provider.Dispatch(ctx, req)
	close(p.sent)
	<-ctx.Done()
	return provider.Handle{}, ctx.Err()
}

// A restart that finds an attempt dispatching reconciles it instead of
// dispatching again (§3.3), and adopts the one build it finds.
func TestHub_RestartRehydratesDispatchingAttempt(t *testing.T) {
	h := newHarness(t)
	plain := h.hosted("gha", 50, linux)
	hang := &hangingDispatch{Provider: plain, sent: make(chan struct{})}
	h.provs[0] = hang
	h.start()
	r := h.submit(h.commit(map[string]string{".ciproxy.yaml": fastManifest}), "fast", "main")
	<-hang.sent
	h.stop()
	if at := h.attempts2(r); at[0].State != wire.AttemptDispatching {
		t.Fatalf("attempt after the crash: %s", at[0].State)
	}
	h.provs[0] = plain
	h.start()
	if run := h.finished(r); run.State != wire.RunPassed {
		t.Fatalf("run: %s", run.State)
	}
	if n, at := plain.Vendor().Builds(), h.attempts(r); n != 1 || len(at) != 1 {
		t.Fatalf("builds %d, attempts %d: want exactly one of each", n, len(at))
	}
}

// attempts2 reads attempts straight from the database file while the hub is down.
func (h *harness) attempts2(runID string) []store.Attempt {
	h.t.Helper()
	db, err := store.Open(filepath.Join(h.home, "ciproxy.db"))
	if err != nil {
		h.t.Fatal(err)
	}
	defer db.Close()
	d, err := db.GetRun(context.Background(), runID)
	if err != nil {
		h.t.Fatal(err)
	}
	return d.Attempts
}

// ambiguousFail fails the first n dispatches ambiguously, creating nothing;
// with a gate, each failure waits for it first.
type ambiguousFail struct {
	*mock.Provider
	n    atomic.Int32
	gate chan struct{}
}

func (p *ambiguousFail) Dispatch(ctx context.Context, req provider.DispatchRequest) (provider.Handle, error) {
	if p.n.Add(-1) >= 0 {
		if p.gate != nil {
			<-p.gate
		}
		return provider.Handle{}, &provider.Error{Class: provider.ClassTransient, Err: errErr("connection reset")}
	}
	return p.Provider.Dispatch(ctx, req)
}

// reconcileDown answers every Reconcile with an error.
type reconcileDown struct{ *mock.Provider }

func (p *reconcileDown) Reconcile(context.Context, provider.DispatchRequest) ([]provider.Handle, error) {
	return nil, &provider.Error{Class: provider.ClassTransient, Err: errErr("vendor API down")}
}

// staleListing fails dispatches ambiguously (creating nothing) and lists an
// extra, older build in every Reconcile answer.
type staleListing struct {
	*mock.Provider
	fails atomic.Int32
	extra atomic.Pointer[provider.Handle]
}

func (p *staleListing) Dispatch(ctx context.Context, req provider.DispatchRequest) (provider.Handle, error) {
	if p.fails.Add(-1) >= 0 {
		return provider.Handle{}, &provider.Error{Class: provider.ClassTransient, Err: errErr("connection reset")}
	}
	return p.Provider.Dispatch(ctx, req)
}

func (p *staleListing) Reconcile(ctx context.Context, req provider.DispatchRequest) ([]provider.Handle, error) {
	hs, err := p.Provider.Reconcile(ctx, req)
	if x := p.extra.Load(); x != nil {
		hs = append(hs, *x)
	}
	return hs, err
}

// outsideBuild makes the vendor start a second, foreign build inside the
// attempt's reconcile window while it dispatches.
type outsideBuild struct{ *mock.Provider }

func (p *outsideBuild) Dispatch(ctx context.Context, req provider.DispatchRequest) (provider.Handle, error) {
	hd, err := p.Provider.Dispatch(ctx, req)
	_, _ = p.Provider.Dispatch(ctx, provider.DispatchRequest{AttemptID: "outside-" + req.AttemptID, CreatedAt: req.CreatedAt})
	return hd, err
}

func TestHub_AmbiguousDispatchUnresolvedIsNotRedispatched(t *testing.T) {
	t.Run("reconcile unsupported is unknown", func(t *testing.T) {
		h := newHarness(t)
		gha := h.hosted("gha", 50, linux, metered(1000, 1, true))
		gha.Vendor().SetDefault(mock.Script{DropReplies: 1, Reconcile: mock.ReconcileUnsupported})
		h.start()
		r := h.submit(h.commit(map[string]string{".ciproxy.yaml": fastManifest}), "fast", "main")
		if run := h.finished(r); run.State != wire.RunErrored {
			t.Fatalf("run: %s", run.State)
		}
		expectLeg(t, h.leg(r, "fast"), wire.LegErrored, wire.ReasonDispatchUnknown)
		at := h.attempts(r)
		if len(at) != 1 || at[0].State != wire.AttemptUnknown || !at[0].BilledEstimated || at[0].BilledMin != 10 {
			t.Fatalf("attempts %+v", at)
		}
		if q := h.quotaRow("gha"); q.UsedMin != 10 || q.ReservedMin != 0 { // the estimate reaches the ledger
			t.Fatalf("ledger used %.1f reserved %.1f, want 10 and 0", q.UsedMin, q.ReservedMin)
		}
		h.clock.Advance(time.Hour)
		settle()
		if n := gha.Vendor().Builds(); n != 1 || len(h.attempts(r)) != 1 {
			t.Fatalf("builds %d: an unresolved dispatch was redispatched", n)
		}
	})
	t.Run("no reconcile answers in the window is unknown", func(t *testing.T) {
		h := newHarness(t)
		gha := h.hosted("gha", 50, linux)
		gha.Vendor().SetDefault(mock.Script{DropReplies: 1, Duration: time.Hour}) // the build exists, its reply is lost
		h.provs[0] = &reconcileDown{gha}
		h.start()
		r := h.submit(h.commit(map[string]string{".ciproxy.yaml": fastManifest}), "fast", "main")
		if run := h.finished(r); run.State != wire.RunErrored {
			t.Fatalf("run: %s", run.State)
		}
		expectLeg(t, h.leg(r, "fast"), wire.LegErrored, wire.ReasonDispatchUnknown)
		h.clock.Advance(time.Hour)
		settle()
		if at := h.attempts(r); len(at) != 1 || at[0].State != wire.AttemptUnknown || gha.Vendor().Builds() != 1 {
			t.Fatalf("attempts %+v, builds %d: an unresolved dispatch must not be retried", at, gha.Vendor().Builds())
		}
	})
	t.Run("an old finished attempt's build is not adopted", func(t *testing.T) {
		h := newHarness(t)
		gha := h.hosted("gha", 50, linux)
		stale := &staleListing{Provider: gha}
		h.provs[0] = stale
		h.start()
		h.commit(map[string]string{".ciproxy.yaml": fastManifest})
		old := h.submit(h.commit(map[string]string{"n": "old"}), "fast", "a")
		h.finished(old)
		h.clock.Advance(48 * time.Hour) // far outside any scan of recent runs
		oa := h.attempts(old)[0]
		stale.extra.Store(&provider.Handle{ExternalID: oa.ExternalID, URL: oa.ExternalURL, Data: oa.HandleData})
		stale.fails.Store(1)
		r := h.submit(h.commit(map[string]string{"n": "new"}), "fast", "b")
		h.until("the reconcile window", 5*time.Second, func() bool {
			at := h.attempts(r) // empty until the scheduler creates the attempt
			return len(at) > 0 && at[0].State != wire.AttemptDispatching
		})
		if at := h.attempts(r)[0]; at.State != wire.AttemptInfraError || at.ExternalID != "" {
			t.Fatalf("attempt %+v adopted the build of %s", at, oa.ID)
		}
	})
	t.Run("several candidates is unknown", func(t *testing.T) {
		h := newHarness(t)
		gha := h.hosted("gha", 50, linux)
		gha.Vendor().SetDefault(mock.Script{DropReplies: 1, Reconcile: mock.ReconcileByWindow, Duration: time.Hour})
		h.provs[0] = &outsideBuild{gha}
		h.start()
		r := h.submit(h.commit(map[string]string{".ciproxy.yaml": fastManifest}), "fast", "main")
		if run := h.finished(r); run.State != wire.RunErrored {
			t.Fatalf("run: %s", run.State)
		}
		if at := h.attempts(r); len(at) != 1 || at[0].State != wire.AttemptUnknown || !strings.Contains(at[0].ErrMsg, "2 candidate") {
			t.Fatalf("attempts %+v", at)
		}
	})
	t.Run("a build of another attempt is not adopted", func(t *testing.T) {
		h := newHarness(t)
		gha := h.hosted("gha", 50, linux)
		flaky := &ambiguousFail{Provider: gha, gate: make(chan struct{})}
		flaky.n.Store(1)
		h.provs[0] = flaky
		gha.Vendor().SetDefault(mock.Script{Reconcile: mock.ReconcileByWindow, Duration: time.Hour})
		h.start()
		h.commit(map[string]string{".ciproxy.yaml": fastManifest})
		a := h.submit(h.commit(map[string]string{"n": "a"}), "fast", "a") // its dispatch fails ambiguously
		h.until("a dispatching", 0, func() bool { return len(h.attempts(a)) == 1 })
		b := h.submit(h.commit(map[string]string{"n": "b"}), "fast", "b") // its build lands in a's window
		h.until("b running", 0, h.legState(b, "fast", wire.LegRunning))
		close(flaky.gate)
		h.until("a's reconcile window", 5*time.Second, func() bool { return h.attempts(a)[0].State != wire.AttemptDispatching })
		at := h.attempts(a)[0]
		if at.State != wire.AttemptInfraError || at.ErrClass != wire.ErrClassTransient || at.ExternalID != "" {
			t.Fatalf("attempt of a: %+v: b's build must not be adopted", at)
		}
	})
	t.Run("none after the window is a transient error, then one retry", func(t *testing.T) {
		h := newHarness(t)
		gha := h.hosted("gha", 50, linux)
		flaky := &ambiguousFail{Provider: gha}
		flaky.n.Store(1)
		h.provs[0] = flaky
		h.start()
		r := h.submit(h.commit(map[string]string{".ciproxy.yaml": fastManifest}), "fast", "main")
		h.until("a minute of reconciling", time.Second, func() bool {
			at := h.attempts(r) // empty until the scheduler creates the attempt
			return len(at) > 0 && h.clock.Now().Sub(at[0].CreatedAt) >= time.Minute
		})
		if at := h.attempts(r); len(at) != 1 || at[0].State != wire.AttemptDispatching || gha.Vendor().Builds() != 0 {
			t.Fatalf("while unresolved: attempts %+v, builds %d", at, gha.Vendor().Builds())
		}
		if run := h.finished(r); run.State != wire.RunPassed {
			t.Fatalf("run: %s", run.State)
		}
		at := h.attempts(r)
		if len(at) != 2 || at[0].State != wire.AttemptInfraError || at[0].ErrClass != wire.ErrClassTransient ||
			at[1].ProviderID != "gha" || gha.Vendor().Builds() != 1 {
			t.Fatalf("attempts %+v, builds %d", at, gha.Vendor().Builds())
		}
		if d := at[0].FinishedAt.Sub(at[0].CreatedAt); d < reconcileFor {
			t.Fatalf("gave up after %v, want the %v window", d, reconcileFor)
		}
	})
}

// Poll, log and artifact failures retry the same handle; after five failed
// downloads the attempt keeps its outcome, incomplete and uncached (I5).
func TestHub_PollAndDownloadFailuresRetrySameHandle(t *testing.T) {
	script := mock.Script{Duration: time.Minute, Log: []byte("log\n"), Artifacts: []mock.File{{Name: "a.txt", Data: []byte("a")}},
		PollFail: mock.Fail{Times: 3}, LogFail: mock.Fail{Times: 2}, ArtifactFail: mock.Fail{Times: 2}}
	t.Run("recovered", func(t *testing.T) {
		h := newHarness(t)
		gha := h.hosted("gha", 50, linux)
		gha.Vendor().SetDefault(script)
		h.start()
		r := h.submit(h.commit(map[string]string{".ciproxy.yaml": fastManifest}), "fast", "main")
		if run := h.finished(r); run.State != wire.RunPassed {
			t.Fatalf("run: %s", run.State)
		}
		at := h.attempts(r)
		if len(at) != 1 || gha.Vendor().Builds() != 1 || at[0].ArtifactsState != wire.ArtifactsComplete || !at[0].LogComplete {
			t.Fatalf("attempts %+v, builds %d", at, gha.Vendor().Builds())
		}
		if body, _ := h.log(r, "fast", ""); body != "log\n" {
			t.Fatalf("log %q", body)
		}
	})
	t.Run("exhausted", func(t *testing.T) {
		h := newHarness(t)
		gha := h.hosted("gha", 50, linux)
		s := script
		s.ArtifactFail = mock.Fail{Times: 100}
		gha.Vendor().SetDefault(s)
		h.start()
		r := h.submit(h.commit(map[string]string{".ciproxy.yaml": fastManifest}), "fast", "main")
		if run := h.finished(r); run.State != wire.RunPassed {
			t.Fatalf("run: %s", run.State)
		}
		at := h.attempts(r)
		if len(at) != 1 || gha.Vendor().Builds() != 1 || at[0].ArtifactsState != wire.ArtifactsIncomplete {
			t.Fatalf("attempts %+v, builds %d: never re-run to recover output", at, gha.Vendor().Builds())
		}
		d, _ := h.db.GetRun(context.Background(), r)
		if _, ok, _ := h.db.LookupCache(context.Background(), "example-app", "fast", d.Legs[0].InputHash, h.clock.Now()); ok {
			t.Fatal("an incomplete attempt was cached")
		}
	})
}

// With the home busy, a metered spill provider is held back for spill_after;
// the scheduler's own timer claims the leg at the deadline, with no event.
func TestHub_SpillDeadlineWakesSchedulerWithoutEvents(t *testing.T) {
	h := newHarness(t)
	home := h.hosted("home", 100, linux, maxConcurrent(1))
	spill := h.hosted("spill", 50, linux, metered(1000, 1, false))
	home.Vendor().SetDefault(mock.Script{Duration: time.Hour})
	h.start()
	h.commit(map[string]string{".ciproxy.yaml": fastManifest})
	settle() // the startup probes
	r1 := h.submit(h.commit(map[string]string{"n": "1"}), "fast", "b1")
	h.until("home busy", 0, h.legState(r1, "fast", wire.LegRunning))
	r2 := h.submit(h.commit(map[string]string{"n": "2"}), "fast", "b2")
	settle()
	h.clock.Advance(59 * time.Second)
	settle()
	if l := h.leg(r2, "fast"); l.State != wire.LegQueued || spill.Vendor().Builds() != 0 {
		t.Fatalf("leg %s, spill builds %d before spill_after", l.State, spill.Vendor().Builds())
	}
	h.clock.Advance(time.Second)
	h.until("spill at the deadline", 0, func() bool { return spill.Vendor().Builds() == 1 })
	if at := h.attempts(r2); at[0].ProviderID != "spill" {
		t.Fatalf("attempt on %s", at[0].ProviderID)
	}
}

// slowDispatch blocks the dispatch of one job until the hub stops.
type slowDispatch struct {
	*mock.Provider
	job string
}

func (p *slowDispatch) Dispatch(ctx context.Context, req provider.DispatchRequest) (provider.Handle, error) {
	if req.Job.Name == p.job {
		<-ctx.Done()
		return provider.Handle{}, ctx.Err()
	}
	return p.Provider.Dispatch(ctx, req)
}

func TestHub_SchedulerNeverBlocksOnSlowDispatch(t *testing.T) {
	m := `version: 1
project: example-app
jobs:
  slow: {run: ["a"]}
  one: {run: ["b"]}
  two: {run: ["c"]}
groups:
  all: [slow, one, two]
`
	h := newHarness(t)
	gha := h.hosted("gha", 50, linux, maxConcurrent(5))
	h.provs[0] = &slowDispatch{Provider: gha, job: "slow"}
	h.start()
	c := h.commit(map[string]string{".ciproxy.yaml": m})
	r := h.submit(c, "all", "main")
	h.until("one and two pass", time.Second, func() bool {
		return h.legState(r, "one", wire.LegPassed)() && h.legState(r, "two", wire.LegPassed)()
	})
	r2 := h.submit(h.commit(map[string]string{"n": "x"}), "one", "other")
	if run := h.finished(r2); run.State != wire.RunPassed {
		t.Fatalf("a later run: %s", run.State)
	}
	if l := h.leg(r, "slow"); l.State != wire.LegAssigned || l.Attempts[0].State != wire.AttemptDispatching {
		t.Fatalf("slow leg %s", l.State)
	}
}

// probeGate blocks Probe until released and counts the calls.
type probeGate struct {
	*mock.Provider
	release chan struct{}
	n       atomic.Int32
}

func (p *probeGate) Probe(ctx context.Context) (provider.Status, error) {
	p.n.Add(1)
	select {
	case <-p.release:
	case <-ctx.Done():
		return provider.Status{}, ctx.Err()
	}
	return p.Provider.Probe(ctx)
}

// At start the hub seeds each hosted provider's status from config, so it
// routes before any probe returns; it probes every hosted provider at once,
// then every five minutes.
func TestHub_StartupSeedsAndProbes(t *testing.T) {
	h := newHarness(t)
	probed := provider.Status{Platforms: []provider.Platform{{OS: "linux", Arch: "amd64"}, {OS: "linux", Arch: "arm64"}},
		Detail: []string{"probe ok"}}
	gated := &probeGate{Provider: h.hosted("gha", 50, probed, func(c *config.Provider) {
		c.Runners = map[string]string{"linux/amd64": "ubuntu-24.04"}
	}), release: make(chan struct{})}
	h.provs[0] = gated
	other := h.hosted("cm", 10, linux)
	h.start()
	h.until("cm probed", 0, func() bool { return !h.health("cm").LastProbeAt.IsZero() })

	var seeded provider.Status
	_ = json.Unmarshal(h.health("gha").StatusJSON, &seeded)
	if len(seeded.Platforms) != 1 || seeded.Platforms[0] != (provider.Platform{OS: "linux", Arch: "amd64"}) {
		t.Fatalf("seeded status %+v", seeded)
	}
	r := h.submit(h.commit(map[string]string{".ciproxy.yaml": fastManifest}), "fast", "main")
	h.until("routed on the seeded status", time.Second, func() bool { return gated.Vendor().Builds() == 1 })
	if other.Vendor().Builds() != 0 {
		t.Fatal("routed to the lower-priority provider")
	}
	h.finished(r)

	close(gated.release)
	h.until("gha probed", 0, func() bool { return !h.health("gha").LastProbeAt.IsZero() })
	var st provider.Status
	_ = json.Unmarshal(h.health("gha").StatusJSON, &st)
	if len(st.Platforms) != 2 || len(st.Detail) != 1 {
		t.Fatalf("probed status %+v", st)
	}
	n := gated.n.Load()
	h.until("the next probe", 30*time.Second, func() bool { return gated.n.Load() > n })
}

// An unsent worker lease expires at claim time + 60s: the attempt is lost,
// the leg requeued (§5.2 Lease, Expiry).
func TestHub_UnsentLeaseExpiresLost(t *testing.T) {
	h := newHarness(t)
	w := mock.New(mock.Config{Info: provider.Info{ID: "mac-1", Type: "mock", Trust: provider.TrustLocal, Priority: 100,
		Ref: provider.RefNone, Logs: provider.LogPush}, Vendor: mock.NewVendor(h.clock.Now)})
	w.Vendor().SetDefault(mock.Script{Duration: time.Hour})
	h.add(w)
	h.start()
	if _, err := h.db.WorkerHello(context.Background(), store.Hello{ProviderID: "mac-1", BootID: "boot-1",
		Caps: wire.WorkerCaps{OS: "linux", Arch: "amd64", Slots: 1}, Load: wire.WorkerLoad{Accepting: true}, Now: h.clock.Now()}); err != nil {
		t.Fatal(err)
	}
	r := h.submit(h.commit(map[string]string{".ciproxy.yaml": fastManifest}), "fast", "main")
	h.until("claimed", 0, func() bool { return len(h.attempts(r)) == 1 })
	h.clock.Advance(59 * time.Second)
	settle()
	if at := h.attempts(r)[0]; !at.Live() {
		t.Fatalf("attempt %s before its lease expiry", at.State)
	}
	h.clock.Advance(time.Second)
	h.until("lease expiry", 0, func() bool { return h.attempts(r)[0].State == wire.AttemptLost })
	if l := h.leg(r, "fast"); l.State != wire.LegQueued || len(l.Attempts) != 1 {
		t.Fatalf("leg %s after a lost first attempt", l.State)
	}
}

// overtaken simulates the worker handler acting between ClaimLeg and the
// runner's MarkDispatched: the sync delivered the lease and the result
// finalized the attempt (or it was already marked running elsewhere).
type overtaken struct {
	*mock.Provider
	h        *harness
	finalize bool
}

func (p *overtaken) Dispatch(ctx context.Context, req provider.DispatchRequest) (provider.Handle, error) {
	hd, err := p.Provider.Dispatch(ctx, req)
	if err != nil {
		return hd, err
	}
	now := p.h.clock.Now()
	if p.finalize {
		code := 0
		err = p.h.db.FinalizeAttempt(ctx, store.Finalize{AttemptID: req.AttemptID, State: wire.AttemptPassed, ExitCode: &code,
			ArtifactsState: wire.ArtifactsComplete, CacheAllowed: true, CacheExpiresAt: now.Add(time.Hour), Now: now})
	} else {
		err = p.h.db.MarkDispatched(ctx, req.AttemptID, store.Dispatched{ExternalID: hd.ExternalID, URL: hd.URL, Data: hd.Data}, now)
	}
	if err != nil {
		p.h.t.Errorf("simulated worker handler: %v", err)
	}
	p.h.hub.Changed()
	return hd, nil
}

// MarkDispatched answering ErrStale is not an error and never a redispatch:
// a terminal attempt is done, a running one is polled from its stored handle.
func TestHub_MarkDispatchedStaleIsNotRedispatched(t *testing.T) {
	for _, finalize := range []bool{true, false} {
		name := map[bool]string{true: "finalized by the worker handler", false: "already running"}[finalize]
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			gha := h.hosted("gha", 50, linux)
			gha.Vendor().SetDefault(mock.Script{Duration: time.Minute})
			h.provs[0] = &overtaken{Provider: gha, h: h, finalize: finalize}
			h.start()
			r := h.submit(h.commit(map[string]string{".ciproxy.yaml": fastManifest}), "fast", "main")
			if run := h.finished(r); run.State != wire.RunPassed {
				t.Fatalf("run: %s", run.State)
			}
			h.clock.Advance(time.Hour)
			settle()
			at := h.attempts(r)
			if len(at) != 1 || at[0].State != wire.AttemptPassed || gha.Vendor().Builds() != 1 {
				t.Fatalf("attempts %+v, builds %d", at, gha.Vendor().Builds())
			}
			if !finalize && !at[0].LogComplete { // the runner polled to terminal and fetched the log itself
				t.Fatalf("attempt %+v was not polled to the end", at[0])
			}
		})
	}
}

// poisonHandle returns a handle MarkDispatched cannot store (an injected SQL
// fault): the runner stops with its attempt live and dispatching.
type poisonHandle struct{ *mock.Provider }

func (p *poisonHandle) Dispatch(ctx context.Context, req provider.DispatchRequest) (provider.Handle, error) {
	hd, err := p.Provider.Dispatch(ctx, req)
	hd.ExternalID = "poison-" + hd.ExternalID
	return hd, err
}

// A live attempt whose runner stopped on an error is resumed by the scheduler
// (reconcile, never redispatch) and finishes.
func TestHub_LiveAttemptWithoutRunnerIsResumed(t *testing.T) {
	h := newHarness(t)
	gha := h.hosted("gha", 50, linux)
	h.provs[0] = &poisonHandle{gha}
	h.start()
	raw, err := sql.Open("sqlite", filepath.Join(h.home, "ciproxy.db")+"?_pragma=busy_timeout(5000)") // the real file; the fault is a trigger
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`CREATE TRIGGER inject_fault BEFORE UPDATE OF state ON attempts
		WHEN NEW.external_id LIKE 'poison-%' BEGIN SELECT RAISE(ABORT, 'injected fault'); END`); err != nil {
		t.Fatal(err)
	}
	r := h.submit(h.commit(map[string]string{".ciproxy.yaml": fastManifest}), "fast", "main")
	if run := h.finished(r); run.State != wire.RunPassed {
		t.Fatalf("run: %s", run.State)
	}
	if at := h.attempts(r); len(at) != 1 || at[0].ExternalID != "mock-1" || gha.Vendor().Builds() != 1 {
		t.Fatalf("attempts %+v, builds %d", at, gha.Vendor().Builds())
	}
}

// pollNoTimes hides the vendor's timestamps.
type pollNoTimes struct{ *mock.Provider }

func (p *pollNoTimes) Poll(ctx context.Context, hd provider.Handle) (provider.Progress, error) {
	pr, err := p.Provider.Poll(ctx, hd)
	pr.StartedAt, pr.FinishedAt = time.Time{}, time.Time{}
	return pr, err
}

// Without vendor timestamps the wall time runs from the stored started_at to
// now (§4.4): never billed as zero.
func TestHub_BillsWallTimeWithoutVendorTimestamps(t *testing.T) {
	h := newHarness(t)
	gha := h.hosted("gha", 50, linux, metered(10000, 10, true))
	gha.Vendor().SetDefault(mock.Script{Duration: 20 * time.Minute})
	h.provs[0] = &pollNoTimes{gha}
	h.start()
	r := h.submit(h.commit(map[string]string{".ciproxy.yaml": fastManifest}), "fast", "main")
	h.until("finished", time.Second, func() bool { return h.run(r).State != wire.RunActive })
	at := h.attempts(r)[0]
	// Detection lags the vendor's end by at most one poll interval (30s).
	if at.BilledMin < 200 || at.BilledMin > 210 || at.StartedAt.IsZero() {
		t.Fatalf("billed %.0f for a 20-minute job at weight 10 (started %v, finished %v)", at.BilledMin, at.StartedAt, at.FinishedAt)
	}
	if q := h.quotaRow("gha"); q.UsedMin != at.BilledMin {
		t.Fatalf("ledger used %.0f, billed %.0f", q.UsedMin, at.BilledMin)
	}
}

// A provider that stays eligible but busy never times a leg out; only a leg
// no provider can take does (§4.2).
func TestHub_BusyEligibleProviderNeverTimesOut(t *testing.T) {
	h := newHarness(t)
	gha := h.hosted("gha", 50, linux, maxConcurrent(1))
	gha.Vendor().SetDefault(mock.Script{Duration: 20 * time.Minute})
	h.start()
	h.commit(map[string]string{".ciproxy.yaml": fastManifest})
	var runs []string
	for i := range 3 { // the third waits 40 minutes, past the 30-minute queue_timeout
		runs = append(runs, h.submit(h.commit(map[string]string{"n": strconv.Itoa(i)}), "fast", "b"+strconv.Itoa(i)))
	}
	for _, r := range runs {
		if run := h.finished(r); run.State != wire.RunPassed {
			t.Fatalf("run %s: %s (%s)", r, run.State, run.Legs[0].Reason)
		}
	}
}

// R6-1: a lost attempt is a transient infrastructure failure, so when the
// worker that lost it is the only eligible provider, the retry goes back to it
// (the default `init --local` topology) instead of waiting out queue_timeout.
func TestHub_LostAttemptRetriesOnTheOnlyProvider(t *testing.T) {
	h := newHarness(t)
	w := mock.New(mock.Config{Info: provider.Info{ID: "mac-1", Type: "mock", Trust: provider.TrustLocal, Priority: 100,
		Ref: provider.RefNone, Logs: provider.LogPush}, Vendor: mock.NewVendor(h.clock.Now)})
	w.Vendor().SetDefault(mock.Script{Duration: time.Hour})
	h.add(w)
	h.start()
	hello := func(boot string) {
		t.Helper()
		if _, err := h.db.WorkerHello(context.Background(), store.Hello{ProviderID: "mac-1", BootID: boot,
			Caps: wire.WorkerCaps{OS: "linux", Arch: "amd64", Slots: 1}, Load: wire.WorkerLoad{Accepting: true}, Now: h.clock.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	hello("boot-1")
	r := h.submit(h.commit(map[string]string{".ciproxy.yaml": fastManifest}), "fast", "main")
	h.until("claimed and leased", 0, func() bool {
		as := h.attempts(r)
		return len(as) == 1 && !as[0].LeaseExpiresAt.IsZero()
	})
	h.clock.Advance(60 * time.Second)
	h.until("lease expiry", 0, func() bool { return h.attempts(r)[0].State == wire.AttemptLost })
	if c := h.attempts(r)[0].ErrClass; c != wire.ErrClassTransient {
		t.Fatalf("lost attempt class = %q, want transient", c)
	}

	hello("boot-2") // the worker comes back (a new session) and is the only eligible provider
	h.hub.Changed() // what the worker handler does after the hello commits
	h.until("retry claimed on the same worker", 0, func() bool { return len(h.attempts(r)) == 2 })
	if a := h.attempts(r)[1]; a.ProviderID != "mac-1" || a.Seq != 2 || !a.Live() {
		t.Fatalf("second attempt = %s on %s seq %d, want live on mac-1 seq 2", a.State, a.ProviderID, a.Seq)
	}
}
