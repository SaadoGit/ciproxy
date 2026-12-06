package mock_test

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/SaadoGit/ciproxy/internal/manifest"
	"github.com/SaadoGit/ciproxy/internal/provider"
	"github.com/SaadoGit/ciproxy/internal/provider/mock"
	"github.com/SaadoGit/ciproxy/internal/provider/providertest"
)

var t0 = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

// rig is a Vendor on a fake clock with one Provider over it.
type rig struct {
	clock  *mock.Clock
	vendor *mock.Vendor
	cfg    mock.Config
	p      *mock.Provider
}

func newRig(info provider.Info) *rig {
	clock := mock.NewClock(t0)
	vendor := mock.NewVendor(clock.Now)
	cfg := mock.Config{Info: info, Vendor: vendor}
	return &rig{clock: clock, vendor: vendor, cfg: cfg, p: mock.New(cfg)}
}

func (r *rig) req(attempt string) provider.DispatchRequest {
	return provider.DispatchRequest{
		AttemptID: attempt, RunID: "run-1", Project: "example-org/example-app",
		Job:    manifest.Job{Name: "fast"},
		Commit: "0123456789abcdef0123456789abcdef01234567", CreatedAt: r.clock.Now(), Timeout: time.Hour,
	}
}

func (r *rig) dispatch(t *testing.T, attempt string) provider.Handle {
	t.Helper()
	hd, err := r.p.Dispatch(t.Context(), r.req(attempt))
	if err != nil {
		t.Fatalf("Dispatch(%s): %v", attempt, err)
	}
	return hd
}

func (r *rig) poll(t *testing.T, hd provider.Handle) provider.Progress {
	t.Helper()
	pr, err := r.p.Poll(t.Context(), hd)
	if err != nil {
		t.Fatalf("Poll: %v", err)
	}
	return pr
}

func TestMock_Conformance(t *testing.T) {
	clock := mock.NewClock(t0)
	vendor := mock.NewVendor(clock.Now)
	// Long enough that only Finish ends a build; a Cancel lands an hour later,
	// so it never beats Finish.
	vendor.SetDefault(mock.Script{
		Duration:    24 * time.Hour,
		CancelDelay: time.Hour,
		Log:         []byte("step 1\nstep 2\n"),
		Artifacts:   []mock.File{{Name: "out/report.txt", Data: []byte("report")}, {Name: "ciproxy-result.json", Data: []byte("{}")}},
	})
	cfg := mock.Config{
		Info:   provider.Info{ID: "mock-1", Type: "mock", Trust: provider.TrustHostedCI, Ref: provider.RefReachable, Logs: provider.LogAfter, ResultFile: true},
		Status: provider.Status{Platforms: []provider.Platform{{OS: "linux", Arch: "amd64"}}, SlotsFree: 1, SlotsTotal: 1},
		Vendor: vendor,
	}
	var attempt string
	var n int
	providertest.Run(t, providertest.Harness{
		New: func() provider.Provider { return mock.New(cfg) },
		Request: func() provider.DispatchRequest {
			n++
			attempt = fmt.Sprintf("attempt-%d", n)
			return provider.DispatchRequest{
				AttemptID: attempt, RunID: "run-1", Project: "example-org/example-app",
				Job:    manifest.Job{Name: "fast"},
				Commit: "0123456789abcdef0123456789abcdef01234567", CreatedAt: clock.Now(), Timeout: time.Hour,
			}
		},
		DropNextDispatchReply: func() { vendor.Update(attempt, func(s *mock.Script) { s.DropReplies++ }) },
		Finish:                func(ph provider.Phase) { vendor.Finish(attempt, ph) },
		FailNextDownloads: func(k int) {
			vendor.Update(attempt, func(s *mock.Script) { s.LogFail.Times += k; s.ArtifactFail.Times += k })
		},
		Builds:  func() int { return vendor.BuildsFor(attempt) },
		Advance: clock.Advance,
	})
}

// TestMock_Conformance_LogPush runs the suite on an adapter whose logs arrive
// by push: the log subtest must skip, the rest must pass.
func TestMock_Conformance_LogPush(t *testing.T) {
	clock := mock.NewClock(t0)
	vendor := mock.NewVendor(clock.Now)
	vendor.SetDefault(mock.Script{Duration: time.Hour, CancelDelay: time.Hour})
	cfg := mock.Config{Info: provider.Info{ID: "worker-1", Type: "mock", Trust: provider.TrustLocal, Ref: provider.RefNone, Logs: provider.LogPush}, Vendor: vendor}
	var attempt string
	var n int
	providertest.Run(t, providertest.Harness{
		New: func() provider.Provider { return mock.New(cfg) },
		Request: func() provider.DispatchRequest {
			n++
			attempt = fmt.Sprintf("attempt-%d", n)
			return provider.DispatchRequest{AttemptID: attempt, Job: manifest.Job{Name: "fast"}, Commit: "abc", CreatedAt: clock.Now()}
		},
		DropNextDispatchReply: func() { vendor.Update(attempt, func(s *mock.Script) { s.DropReplies++ }) },
		Finish:                func(ph provider.Phase) { vendor.Finish(attempt, ph) },
		FailNextDownloads:     func(k int) { vendor.Update(attempt, func(s *mock.Script) { s.ArtifactFail.Times += k }) },
		Builds:                func() int { return vendor.BuildsFor(attempt) },
		Advance:               clock.Advance,
	})
}

func TestMock_DroppedReplyThenReconcileFindsExactlyOneBuild(t *testing.T) {
	r := newRig(provider.Info{Logs: provider.LogAfter})
	r.vendor.SetAttempt("a1", mock.Script{DropReplies: 1})

	_, err := r.p.Dispatch(t.Context(), r.req("a1"))
	var pe *provider.Error
	if !errors.As(err, &pe) || pe.Definite || pe.Class != provider.ClassTransient {
		t.Fatalf("dropped reply error = %v, want an ambiguous transient provider.Error", err)
	}
	if got := r.vendor.BuildsFor("a1"); got != 1 {
		t.Fatalf("builds after the dropped reply = %d, want 1", got)
	}
	// A restarted hub: a new Provider over the same Vendor.
	hs, err := mock.New(r.cfg).Reconcile(t.Context(), r.req("a1"))
	if err != nil || len(hs) != 1 {
		t.Fatalf("Reconcile = %v, %v, want one handle", hs, err)
	}
	if got := r.vendor.BuildsFor("a1"); got != 1 {
		t.Fatalf("builds after Reconcile = %d, want 1", got)
	}
	if pr := r.poll(t, hs[0]); pr.Phase != provider.PhaseRunning && pr.Phase != provider.PhasePassed {
		t.Errorf("Poll on the adopted handle = %q", pr.Phase)
	}
	// The next Dispatch is not dropped: a hub that redispatched would make a second build.
	r.dispatch(t, "a1")
	if got := r.vendor.BuildsFor("a1"); got != 2 {
		t.Fatalf("builds after a redispatch = %d, want 2", got)
	}
	if hs, _ := r.p.Reconcile(t.Context(), r.req("a1")); len(hs) != 2 {
		t.Errorf("Reconcile after a redispatch returned %d candidates, want 2", len(hs))
	}
}

func TestMock_DurationsFollowTheInjectedClock(t *testing.T) {
	r := newRig(provider.Info{})
	billed := 5.5
	r.vendor.SetJob("fast", mock.Script{
		QueueDelay: time.Minute, Duration: 5 * time.Minute, Phase: provider.PhaseFailed, ExitCode: 3,
		ObservedCommit: "feedface", BilledMinutes: &billed, Detail: "step 2",
	})
	hd := r.dispatch(t, "a1")

	if pr := r.poll(t, hd); pr.Phase != provider.PhaseQueued || !pr.StartedAt.IsZero() || pr.ObservedCommit != "" {
		t.Errorf("at t0: %+v, want queued with nothing known", pr)
	}
	r.clock.Advance(time.Minute)
	if pr := r.poll(t, hd); pr.Phase != provider.PhaseRunning || !pr.StartedAt.Equal(t0.Add(time.Minute)) || pr.ObservedCommit != "feedface" {
		t.Errorf("after the queue delay: %+v, want running since t0+1m on commit feedface", pr)
	}
	r.clock.Advance(5*time.Minute - time.Nanosecond)
	if pr := r.poll(t, hd); pr.Phase != provider.PhaseRunning || !pr.FinishedAt.IsZero() {
		t.Errorf("one tick before the end: %+v, want running", pr)
	}
	r.clock.Advance(time.Nanosecond)
	pr := r.poll(t, hd)
	if pr.Phase != provider.PhaseFailed || !pr.FinishedAt.Equal(t0.Add(6*time.Minute)) || pr.Detail != "step 2" {
		t.Fatalf("at the end: %+v, want failed at t0+6m", pr)
	}
	if pr.ExitCode == nil || *pr.ExitCode != 3 || pr.BilledMinutes == nil || *pr.BilledMinutes != 5.5 {
		t.Errorf("exit code and billed minutes = %v, %v, want 3 and 5.5", pr.ExitCode, pr.BilledMinutes)
	}
}

func TestMock_ScriptPrecedenceAttemptJobDefault(t *testing.T) {
	r := newRig(provider.Info{})
	r.vendor.SetDefault(mock.Script{Phase: provider.PhaseInfraError})
	r.vendor.SetJob("fast", mock.Script{Phase: provider.PhaseFailed})
	r.vendor.SetAttempt("special", mock.Script{Phase: provider.PhaseCanceled})
	want := map[string]provider.Phase{"special": provider.PhaseCanceled, "plain": provider.PhaseFailed}
	for id, ph := range want {
		if got := r.poll(t, r.dispatch(t, id)).Phase; got != ph {
			t.Errorf("attempt %s ended %q, want %q", id, got, ph)
		}
	}
	other := r.req("other")
	other.Job.Name = "slow"
	hd, err := r.p.Dispatch(t.Context(), other)
	if err != nil {
		t.Fatal(err)
	}
	if got := r.poll(t, hd).Phase; got != provider.PhaseInfraError {
		t.Errorf("job without a script ended %q, want the default's infra_error", got)
	}
}

func TestMock_CancelTakesEffectAfterItsDelayAndPollingContinues(t *testing.T) {
	r := newRig(provider.Info{})
	r.vendor.SetDefault(mock.Script{Duration: time.Hour, CancelDelay: 30 * time.Second})
	hd := r.dispatch(t, "a1")
	r.clock.Advance(10 * time.Second)
	if err := r.p.Cancel(t.Context(), hd); err != nil {
		t.Fatal(err)
	}
	r.clock.Advance(29 * time.Second)
	if pr := r.poll(t, hd); pr.Phase != provider.PhaseRunning {
		t.Fatalf("before the cancel lands: %q, want running", pr.Phase)
	}
	r.clock.Advance(time.Second)
	if pr := r.poll(t, hd); pr.Phase != provider.PhaseCanceled || !pr.FinishedAt.Equal(t0.Add(40*time.Second)) {
		t.Fatalf("after the cancel lands: %+v, want canceled at t0+40s", pr)
	}
	// A cancel that arrives after the build finished changes nothing.
	r.vendor.SetAttempt("a2", mock.Script{Duration: time.Minute})
	h2 := r.dispatch(t, "a2")
	r.clock.Advance(time.Minute)
	if err := r.p.Cancel(t.Context(), h2); err != nil {
		t.Fatal(err)
	}
	if pr := r.poll(t, h2); pr.Phase != provider.PhasePassed {
		t.Errorf("late cancel changed the outcome to %q", pr.Phase)
	}
}

func TestMock_CancelUnsupportedAndUnsolicitedVendorCancel(t *testing.T) {
	r := newRig(provider.Info{})
	r.vendor.SetAttempt("a1", mock.Script{Duration: time.Hour, CancelUnsupported: true})
	if err := r.p.Cancel(t.Context(), r.dispatch(t, "a1")); !errors.Is(err, provider.ErrUnsupported) {
		t.Errorf("Cancel = %v, want ErrUnsupported", err)
	}
	r.vendor.SetAttempt("a2", mock.Script{Duration: time.Hour, VendorCancel: true, VendorCancelAfter: 2 * time.Minute})
	hd := r.dispatch(t, "a2")
	r.clock.Advance(time.Minute)
	if pr := r.poll(t, hd); pr.Phase != provider.PhaseRunning {
		t.Fatalf("before the vendor cancels: %q", pr.Phase)
	}
	r.clock.Advance(time.Minute)
	if pr := r.poll(t, hd); pr.Phase != provider.PhaseCanceled {
		t.Errorf("after the vendor cancels: %q, want canceled with no Cancel call", pr.Phase)
	}
}

func TestMock_FaultsRunTheirCountThenSucceed(t *testing.T) {
	r := newRig(provider.Info{Logs: provider.LogAfter})
	r.vendor.SetAttempt("a1", mock.Script{
		PollFail:     mock.Fail{Times: 2, Class: provider.ClassRateLimit, RetryAfter: 30 * time.Second},
		LogFail:      mock.Fail{Times: 1},
		ArtifactFail: mock.Fail{Times: 1, Class: provider.ClassAuth},
		Log:          []byte("hello"),
		Artifacts:    []mock.File{{Name: "a.txt", Data: []byte("abc")}},
	})
	hd := r.dispatch(t, "a1")
	for range 2 {
		_, err := r.p.Poll(t.Context(), hd)
		var pe *provider.Error
		if !errors.As(err, &pe) || pe.Class != provider.ClassRateLimit || pe.RetryAfter != 30*time.Second {
			t.Fatalf("Poll = %v, want a rate_limit error with RetryAfter 30s", err)
		}
	}
	if pr := r.poll(t, hd); pr.Phase != provider.PhasePassed {
		t.Fatalf("Poll after the faults = %q", pr.Phase)
	}
	var buf bytes.Buffer
	if err := r.p.StreamLogs(t.Context(), hd, &buf); err == nil {
		t.Fatal("first StreamLogs succeeded, want the scripted failure")
	}
	if err := r.p.StreamLogs(t.Context(), hd, &buf); err != nil || buf.String() != "hello" {
		t.Fatalf("second StreamLogs = %q, %v", buf.String(), err)
	}
	dir := t.TempDir()
	_, err := r.p.FetchArtifacts(t.Context(), hd, dir)
	var pe *provider.Error
	if !errors.As(err, &pe) || pe.Class != provider.ClassAuth {
		t.Fatalf("first FetchArtifacts = %v, want an auth error", err)
	}
	arts, err := r.p.FetchArtifacts(t.Context(), hd, dir)
	data, _ := os.ReadFile(filepath.Join(dir, "a.txt"))
	if err != nil || len(arts) != 1 || arts[0] != (provider.Artifact{Name: "a.txt", Size: 3}) || string(data) != "abc" {
		t.Fatalf("second FetchArtifacts = %v, %v, file %q", arts, err, data)
	}
	if got := r.vendor.BuildsFor("a1"); got != 1 {
		t.Errorf("faults created builds: %d", got)
	}
}

func TestMock_DispatchFailuresDefiniteAndAmbiguousCreateNoBuild(t *testing.T) {
	r := newRig(provider.Info{})
	r.vendor.SetAttempt("def", mock.Script{DispatchFail: mock.Fail{Times: 1, Class: provider.ClassInvalid, Definite: true}})
	r.vendor.SetAttempt("amb", mock.Script{DispatchFail: mock.Fail{Times: 1}})
	for id, definite := range map[string]bool{"def": true, "amb": false} {
		_, err := r.p.Dispatch(t.Context(), r.req(id))
		var pe *provider.Error
		if !errors.As(err, &pe) || pe.Definite != definite {
			t.Errorf("%s: Dispatch = %v, want Definite=%v", id, err, definite)
		}
		if got := r.vendor.BuildsFor(id); got != 0 {
			t.Errorf("%s: a failed dispatch created %d builds", id, got)
		}
		if hs, err := r.p.Reconcile(t.Context(), r.req(id)); err != nil || len(hs) != 0 {
			t.Errorf("%s: Reconcile = %v, %v, want nothing", id, hs, err)
		}
	}
}

func TestMock_ReconcileModes(t *testing.T) {
	r := newRig(provider.Info{})
	r.dispatch(t, "a1")
	r.clock.Advance(time.Minute)
	r.dispatch(t, "a2")
	r.clock.Advance(time.Minute)
	late := r.req("a3") // created after both builds; CreatedAt is the lower bound
	r.vendor.SetAttempt("a3", mock.Script{Reconcile: mock.ReconcileByWindow})
	r.dispatch(t, "a3")
	hs, err := r.p.Reconcile(t.Context(), late)
	if err != nil || len(hs) != 1 {
		t.Errorf("window from after a1 and a2: %v, %v, want only a3's build", hs, err)
	}
	early := r.req("a3")
	early.CreatedAt = t0
	if hs, _ := r.p.Reconcile(t.Context(), early); len(hs) != 3 {
		t.Errorf("window from t0: %d candidates, want 3 (the hub drops the foreign ones)", len(hs))
	}
	r.vendor.SetAttempt("a4", mock.Script{Reconcile: mock.ReconcileUnsupported})
	if _, err := r.p.Reconcile(t.Context(), r.req("a4")); !errors.Is(err, provider.ErrUnsupported) {
		t.Errorf("Reconcile = %v, want ErrUnsupported", err)
	}
}

func TestMock_DispatchIsSafeForConcurrentAttempts(t *testing.T) {
	r := newRig(provider.Info{})
	const n = 32
	var wg sync.WaitGroup
	ids := make([]string, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			hd, err := mock.New(r.cfg).Dispatch(t.Context(), r.req(fmt.Sprintf("a%d", i)))
			if err != nil {
				t.Errorf("Dispatch a%d: %v", i, err)
			}
			ids[i] = hd.ExternalID
		}()
	}
	wg.Wait()
	seen := map[string]bool{}
	for _, id := range ids {
		if id == "" || seen[id] {
			t.Fatalf("ExternalIDs are not unique and non-empty: %v", ids)
		}
		seen[id] = true
	}
	if got := r.vendor.Builds(); got != n {
		t.Errorf("builds = %d, want %d", got, n)
	}
	for i := range n {
		if got := r.vendor.BuildsFor(fmt.Sprintf("a%d", i)); got != 1 {
			t.Errorf("attempt a%d has %d builds, want 1", i, got)
		}
	}
}

func TestMock_StrictAboutCallOrderAndInfo(t *testing.T) {
	r := newRig(provider.Info{Logs: provider.LogAfter})
	r.vendor.SetDefault(mock.Script{Duration: time.Hour})
	hd := r.dispatch(t, "a1")
	if err := r.p.StreamLogs(t.Context(), hd, &bytes.Buffer{}); err == nil {
		t.Error("StreamLogs on a running LogAfter build succeeded; the hub calls it after the run is terminal")
	}
	if _, err := r.p.FetchArtifacts(t.Context(), hd, t.TempDir()); err == nil {
		t.Error("FetchArtifacts on a running build succeeded")
	}
	if _, err := r.p.Poll(t.Context(), provider.Handle{ExternalID: "mock-999"}); !errors.Is(err, provider.ErrNotFound) {
		t.Errorf("Poll on an unknown build = %v, want ErrNotFound", err)
	}
	hd.Data = nil
	if _, err := r.p.Poll(t.Context(), hd); err == nil {
		t.Error("Poll without Handle.Data succeeded; the adapter must read what it persisted")
	}
	push := mock.New(mock.Config{Info: provider.Info{Logs: provider.LogPush}, Vendor: r.vendor})
	if err := push.StreamLogs(t.Context(), r.dispatch(t, "a2"), &bytes.Buffer{}); !errors.Is(err, provider.ErrUnsupported) {
		t.Errorf("StreamLogs on a LogPush provider = %v, want ErrUnsupported", err)
	}
	if info := push.Info(); info.ID != "mock" || info.Type != "mock" {
		t.Errorf("default Info = %+v", info)
	}
}

func TestMock_ProbeReturnsACopyOfTheConfiguredStatus(t *testing.T) {
	st := provider.Status{Platforms: []provider.Platform{{OS: "linux", Arch: "arm64"}}, Jobs: []string{}, SlotsFree: 2, SlotsTotal: 4}
	p := mock.New(mock.Config{Status: st})
	got, err := p.Probe(t.Context())
	if err != nil || got.SlotsFree != 2 || got.Jobs == nil {
		t.Fatalf("Probe = %+v, %v (Jobs must stay non-nil: mapped provider with no jobs)", got, err)
	}
	got.Platforms[0].OS = "windows"
	if again, _ := p.Probe(t.Context()); again.Platforms[0].OS != "linux" {
		t.Error("mutating a Probe result changed the provider's Status")
	}
}
