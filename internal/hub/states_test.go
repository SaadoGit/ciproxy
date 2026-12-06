package hub

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SaadoGit/ciproxy/internal/provider"
	"github.com/SaadoGit/ciproxy/internal/provider/mock"
	"github.com/SaadoGit/ciproxy/internal/wire"
)

// A green run is cached: the same commit and job pass again from the cache
// with no new build, serving the first attempt's redacted log and artifacts.
func TestHub_PassAndCacheHit(t *testing.T) {
	h := newHarness(t)
	gha := h.hosted("gha", 50, linux)
	gha.Vendor().SetDefault(mock.Script{Duration: time.Minute, Log: []byte("token " + testToken + " ok\n"),
		Artifacts: []mock.File{{Name: "out/app.bin", Data: []byte("bin")}}})
	h.start()
	c := h.commit(map[string]string{".ciproxy.yaml": fastManifest})

	r1 := h.submit(c, "fast", "feature/a")
	if run := h.finished(r1); run.State != wire.RunPassed {
		t.Fatalf("run 1: %s", run.State)
	}
	l1 := h.leg(r1, "fast")
	a1 := l1.Attempts[0]
	if a1.State != wire.AttemptPassed || !a1.LogComplete || a1.ArtifactsState != wire.ArtifactsComplete || l1.ResultAttemptID != a1.ID {
		t.Fatalf("attempt 1: %+v (leg result %s)", a1, l1.ResultAttemptID)
	}
	if body, hd := h.log(r1, "fast", ""); body != "token *** ok\n" || hd.Get(wire.HeaderComplete) != "true" {
		t.Fatalf("log %q (complete %s): the client token must be redacted", body, hd.Get(wire.HeaderComplete))
	}

	r2 := h.submit(c, "fast", "feature/b") // pinned already: ready at submit, served from the cache
	run2 := h.run(r2)
	l2 := run2.Legs[0]
	expectLeg(t, l2, wire.LegPassed, wire.ReasonCached)
	if run2.State != wire.RunPassed || l2.ResultAttemptID != a1.ID || len(l2.Attempts) != 0 {
		t.Fatalf("run 2: %s, leg %+v", run2.State, l2)
	}
	if n := gha.Vendor().Builds(); n != 1 {
		t.Fatalf("vendor builds = %d, want 1", n)
	}
	if body, _ := h.log(r2, "fast", ""); body != "token *** ok\n" {
		t.Fatalf("cached leg log %q", body)
	}
	var arts wire.ArtifactList
	h.call("GET", "/v1/runs/"+r2+"/legs/fast/artifacts", nil, &arts)
	if arts.Attempt != a1.ID || len(arts.Artifacts) != 1 || arts.Artifacts[0].Path != "out/app.bin" {
		t.Fatalf("cached artifacts %+v", arts)
	}
}

func TestHub_JobFailureIsNotRetried(t *testing.T) {
	h := newHarness(t)
	gha := h.hosted("gha", 50, linux)
	h.hosted("cm", 40, linux) // a second provider is available, and unused
	gha.Vendor().SetDefault(mock.Script{Phase: provider.PhaseFailed, ExitCode: 3})
	h.start()
	r := h.submit(h.commit(map[string]string{".ciproxy.yaml": fastManifest}), "fast", "main")
	if run := h.finished(r); run.State != wire.RunFailed {
		t.Fatalf("run: %s", run.State)
	}
	l := h.leg(r, "fast")
	expectLeg(t, l, wire.LegFailed, wire.ReasonNone)
	if l.ExitCode == nil || *l.ExitCode != 3 || len(l.Attempts) != 1 {
		t.Fatalf("leg %+v: want exit 3 after one attempt", l)
	}
	d, _ := h.db.GetRun(context.Background(), r)
	if _, ok, _ := h.db.LookupCache(context.Background(), "example-app", "fast", d.Legs[0].InputHash, h.clock.Now()); ok {
		t.Fatal("a failure was cached")
	}
}

// An infrastructure failure is retried once, on another provider.
func TestHub_InfraErrorRetriesOnceElsewhere(t *testing.T) {
	h := newHarness(t)
	a := h.hosted("a", 100, linux)
	b := h.hosted("b", 50, linux)
	a.Vendor().SetDefault(mock.Script{Phase: provider.PhaseInfraError, Detail: "runner died"})
	h.start()
	r := h.submit(h.commit(map[string]string{".ciproxy.yaml": fastManifest}), "fast", "main")
	if run := h.finished(r); run.State != wire.RunPassed {
		t.Fatalf("run: %s", run.State)
	}
	at := h.attempts(r)
	if len(at) != 2 || at[0].ProviderID != "a" || at[0].State != wire.AttemptInfraError ||
		at[1].ProviderID != "b" || at[1].State != wire.AttemptPassed {
		t.Fatalf("attempts: %+v", at)
	}
	if a.Vendor().Builds() != 1 || b.Vendor().Builds() != 1 {
		t.Fatalf("builds a=%d b=%d", a.Vendor().Builds(), b.Vendor().Builds())
	}
}

func TestHub_RetryNeverErrors(t *testing.T) {
	h := newHarness(t)
	a := h.hosted("a", 100, linux)
	b := h.hosted("b", 50, linux)
	a.Vendor().SetDefault(mock.Script{Phase: provider.PhaseInfraError})
	h.start()
	m := strings.Replace(fastManifest, `    run: ["make test"]`, "    retry: never\n    run: [\"make publish\"]", 1)
	r := h.submit(h.commit(map[string]string{".ciproxy.yaml": m}), "fast", "main")
	if run := h.finished(r); run.State != wire.RunErrored {
		t.Fatalf("run: %s", run.State)
	}
	expectLeg(t, h.leg(r, "fast"), wire.LegErrored, wire.ReasonRetriesExhausted)
	if n := len(h.attempts(r)); n != 1 || b.Vendor().Builds() != 0 {
		t.Fatalf("attempts %d, builds on b %d: retry: never must not redispatch", n, b.Vendor().Builds())
	}
}

const dagManifest = `version: 1
project: example-app
jobs:
  build:
    run: ["make"]
  test:
    after: [build]
    run: ["make test"]
  package:
    after: [test]
    run: ["make dist"]
  lint:
    run: ["make lint"]
groups:
  all: [package, lint]
`

func TestHub_DAGUnblocksDependent(t *testing.T) {
	h := newHarness(t)
	gha := h.hosted("gha", 50, linux)
	gha.Vendor().SetJob("build", mock.Script{Duration: 3 * time.Minute})
	h.start()
	r := h.submit(h.commit(map[string]string{".ciproxy.yaml": dagManifest}), "test", "main")
	h.until("build running", time.Second, h.legState(r, "build", wire.LegRunning))
	if l := h.leg(r, "test"); l.State != wire.LegBlocked || gha.Vendor().Builds() != 1 {
		t.Fatalf("test leg %s with %d builds while build runs", l.State, gha.Vendor().Builds())
	}
	if run := h.finished(r); run.State != wire.RunPassed {
		t.Fatalf("run: %s", run.State)
	}
	at := h.attempts(r)
	if len(at) != 2 || at[1].CreatedAt.Before(at[0].FinishedAt) {
		t.Fatalf("attempts %+v: test must start after build finished", at)
	}
}

func TestHub_DepFailureSkipsWholeSubtree(t *testing.T) {
	h := newHarness(t)
	gha := h.hosted("gha", 50, linux)
	gha.Vendor().SetJob("build", mock.Script{Phase: provider.PhaseFailed})
	h.start()
	r := h.submit(h.commit(map[string]string{".ciproxy.yaml": dagManifest}), "all", "main")
	if run := h.finished(r); run.State != wire.RunFailed {
		t.Fatalf("run: %s", run.State)
	}
	expectLeg(t, h.leg(r, "build"), wire.LegFailed, wire.ReasonNone)
	expectLeg(t, h.leg(r, "test"), wire.LegSkipped, wire.ReasonDepFailed)
	expectLeg(t, h.leg(r, "package"), wire.LegSkipped, wire.ReasonDepFailed)
	expectLeg(t, h.leg(r, "lint"), wire.LegPassed, wire.ReasonNone)
	if n := gha.Vendor().Builds(); n != 2 {
		t.Fatalf("builds = %d, want build and lint only", n)
	}
}

// A child whose own inputs are unchanged would hit the cache, but the cache
// is consulted only once its parents passed: a failed parent skips it.
func TestHub_CachedChildSkippedWhenParentFails(t *testing.T) {
	m := `version: 1
project: example-app
jobs:
  lib:
    paths: ["lib/**"]
    run: ["make lib"]
  app:
    after: [lib]
    paths: ["app/**"]
    run: ["make app"]
`
	h := newHarness(t)
	gha := h.hosted("gha", 50, linux)
	h.start()
	r1 := h.submit(h.commit(map[string]string{".ciproxy.yaml": m, "lib/x": "1", "app/y": "1"}), "app", "main")
	if run := h.finished(r1); run.State != wire.RunPassed {
		t.Fatalf("run 1: %s", run.State)
	}
	gha.Vendor().SetJob("lib", mock.Script{Phase: provider.PhaseFailed})
	r2 := h.submit(h.commit(map[string]string{"lib/x": "2"}), "app", "main")
	if run := h.finished(r2); run.State != wire.RunFailed {
		t.Fatalf("run 2: %s", run.State)
	}
	expectLeg(t, h.leg(r2, "app"), wire.LegSkipped, wire.ReasonDepFailed)
	appHash := func(runID string) string {
		d, _ := h.db.GetRun(context.Background(), runID)
		for _, l := range d.Legs {
			if l.Job == "app" {
				return l.InputHash
			}
		}
		return ""
	}
	if a, b := appHash(r1), appHash(r2); a == "" || a != b {
		t.Fatalf("app's input hash changed (%s vs %s): the test would not prove anything", a, b)
	}
}

func TestHub_UnsolicitedVendorCancelIsErroredNotRetried(t *testing.T) {
	h := newHarness(t)
	gha := h.hosted("gha", 50, linux)
	h.hosted("cm", 40, linux)
	gha.Vendor().SetDefault(mock.Script{Duration: 5 * time.Minute, VendorCancel: true, VendorCancelAfter: time.Minute})
	h.start()
	r := h.submit(h.commit(map[string]string{".ciproxy.yaml": fastManifest}), "fast", "main")
	if run := h.finished(r); run.State != wire.RunErrored {
		t.Fatalf("run: %s", run.State)
	}
	expectLeg(t, h.leg(r, "fast"), wire.LegErrored, wire.ReasonProviderCanceled)
	if at := h.attempts(r); len(at) != 1 || at[0].State != wire.AttemptCanceled {
		t.Fatalf("attempts %+v", at)
	}
}

func TestHub_QueueTimeoutNoProvider(t *testing.T) {
	h := newHarness(t)
	gha := h.hosted("gha", 50, linux)
	h.start()
	m := strings.Replace(fastManifest, "  fast:\n", "  fast:\n    requires: {os: windows}\n", 1)
	r := h.submit(h.commit(map[string]string{".ciproxy.yaml": m}), "fast", "main")
	settle()
	h.clock.Advance(29*time.Minute + 59*time.Second)
	settle()
	if l := h.leg(r, "fast"); l.State != wire.LegQueued {
		t.Fatalf("leg %s before queue_timeout", l.State)
	}
	h.clock.Advance(time.Second)
	h.until("queue timeout", 0, h.legState(r, "fast", wire.LegErrored))
	expectLeg(t, h.leg(r, "fast"), wire.LegErrored, wire.ReasonNoProvider)
	if run := h.run(r); run.State != wire.RunErrored || gha.Vendor().Builds() != 0 {
		t.Fatalf("run %s, builds %d", run.State, gha.Vendor().Builds())
	}
}

// definiteFail fails the first n dispatches with a Definite error.
type definiteFail struct {
	*mock.Provider
	n   atomic.Int32
	err *provider.Error
}

func (p *definiteFail) Dispatch(ctx context.Context, req provider.DispatchRequest) (provider.Handle, error) {
	if p.n.Add(-1) >= 0 {
		return provider.Handle{}, p.err
	}
	return p.Provider.Dispatch(ctx, req)
}

// A rate limit cools the provider down for Retry-After: the leg retries
// elsewhere, new legs avoid it until the cooldown ends, then it is used again.
func TestHub_RateLimitCoolsProviderDown(t *testing.T) {
	h := newHarness(t)
	a := &definiteFail{Provider: h.hosted("a", 100, linux), err: &provider.Error{Class: provider.ClassRateLimit,
		Definite: true, RetryAfter: 10 * time.Minute, Err: errErr("429 too many requests")}}
	a.n.Store(1)
	h.provs[0] = a
	h.hosted("b", 50, linux)
	h.start()
	h.commit(map[string]string{".ciproxy.yaml": fastManifest})
	m := func(i int) map[string]string { return map[string]string{"n": string(rune('0' + i))} }

	r1 := h.submit(h.commit(m(1)), "fast", "b1")
	h.finished(r1)
	at := h.attempts(r1)
	if len(at) != 2 || at[0].ProviderID != "a" || at[0].ErrClass != wire.ErrClassRateLimit || at[1].ProviderID != "b" {
		t.Fatalf("run 1 attempts %+v", at)
	}
	hl := h.health("a")
	if d := hl.CooldownUntil.Sub(at[0].CreatedAt); hl.CooldownClass != wire.ErrClassRateLimit || d < 10*time.Minute || d > 11*time.Minute {
		t.Fatalf("health of a: %+v", hl)
	}

	r2 := h.submit(h.commit(m(2)), "fast", "b2")
	h.finished(r2)
	if at := h.attempts(r2); len(at) != 1 || at[0].ProviderID != "b" {
		t.Fatalf("run 2 during the cooldown: %+v", at)
	}
	h.until("cooldown end", 30*time.Second, func() bool { return !h.clock.Now().Before(hl.CooldownUntil) })
	r3 := h.submit(h.commit(m(3)), "fast", "b3")
	h.finished(r3)
	if at := h.attempts(r3); len(at) != 1 || at[0].ProviderID != "a" {
		t.Fatalf("run 3 after the cooldown: %+v", at)
	}
}

type errErr string

func (e errErr) Error() string { return string(e) }
