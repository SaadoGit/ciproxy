package hub

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/SaadoGit/ciproxy/internal/provider/mock"
	"github.com/SaadoGit/ciproxy/internal/quota"
	"github.com/SaadoGit/ciproxy/internal/wire"
)

// Supersede is applied when a run becomes ready, never at submit, by run ID
// order: an older active run of the key is canceled whatever its source state.
func TestHub_SupersedeAppliedAtReadinessByIDOrder(t *testing.T) {
	h := newHarness(t)
	gha := h.hosted("gha", 50, linux)
	gha.Vendor().SetDefault(mock.Script{Duration: time.Hour})
	h.start()
	h.commit(map[string]string{".ciproxy.yaml": fastManifest})

	// The newer run's bundle arrives first: the older pending run is canceled.
	ca := h.commit(map[string]string{"n": "a"})
	a := h.submitOnly(ca, "fast", "feature/x", wire.RunFlags{})
	cb := h.commit(map[string]string{"n": "b"})
	b := h.submitOnly(cb, "fast", "feature/x", wire.RunFlags{})
	if a.RunID >= b.RunID || a.Source != wire.SourcePending || b.Source != wire.SourcePending {
		t.Fatalf("submits: %+v %+v", a, b)
	}
	if run := h.run(a.RunID); run.State != wire.RunActive {
		t.Fatalf("submit superseded run A: %s", run.State)
	}
	if s := h.upload(b.RunID, cb, b.Have); s != http.StatusNoContent {
		t.Fatalf("upload B: %d", s)
	}
	ra := h.run(a.RunID)
	if ra.State != wire.RunCanceled || ra.CancelReason != wire.CancelSuperseded || ra.SupersededBy != b.RunID {
		t.Fatalf("run A: %s %s by %q", ra.State, ra.CancelReason, ra.SupersededBy)
	}
	if s := h.upload(a.RunID, ca, a.Have); s != http.StatusConflict {
		t.Fatalf("late upload of the superseded run: %d, want 409", s)
	}
	if run := h.run(b.RunID); run.State != wire.RunActive {
		t.Fatalf("run B: %s", run.State)
	}

	// The older run becomes ready first and runs; the newer one's readiness
	// cancels it. A run on another branch is untouched.
	cc := h.commit(map[string]string{"n": "c"})
	c := h.submitOnly(cc, "fast", "feature/y", wire.RunFlags{})
	cd := h.commit(map[string]string{"n": "d"})
	d := h.submitOnly(cd, "fast", "feature/y", wire.RunFlags{})
	h.upload(c.RunID, cc, c.Have)
	h.until("run C running", time.Second, h.legState(c.RunID, "fast", wire.LegRunning))
	h.upload(d.RunID, cd, d.Have)
	rc := h.run(c.RunID)
	if rc.State != wire.RunCanceled || rc.SupersededBy != d.RunID || rc.Legs[0].Reason != wire.ReasonSuperseded {
		t.Fatalf("run C: %s by %q, leg %s", rc.State, rc.SupersededBy, rc.Legs[0].Reason)
	}
	if run := h.run(b.RunID); run.State != wire.RunActive {
		t.Fatalf("run B on another branch: %s", run.State)
	}
}

// A delayed retry of an earlier submission returns the original run and
// supersedes nothing, not even an older run.
func TestSubmit_DelayedRetryNeverSupersedesNewer(t *testing.T) {
	h := newHarness(t)
	gha := h.hosted("gha", 50, linux)
	gha.Vendor().SetDefault(mock.Script{Duration: time.Hour})
	h.start()
	h.commit(map[string]string{".ciproxy.yaml": fastManifest})
	c1 := h.commit(map[string]string{"n": "1"})
	first := wire.SubmitRequest{SubmissionID: "sub-retry", Project: "example-app", Commit: c1, Branch: "feature/x", Target: "fast"}
	var a wire.SubmitResponse
	h.call("POST", "/v1/runs", first, &a)
	h.upload(a.RunID, c1, a.Have)
	b := h.submit(h.commit(map[string]string{"n": "2"}), "fast", "feature/x")
	if ra := h.run(a.RunID); ra.State != wire.RunCanceled || ra.SupersededBy != b {
		t.Fatalf("run A: %s by %q", ra.State, ra.SupersededBy)
	}
	h.until("run B running", 0, h.legState(b, "fast", wire.LegRunning)) // B's own commits are done
	settle()
	before := h.run(b)

	var replay wire.SubmitResponse
	if s := h.call("POST", "/v1/runs", first, &replay); s != http.StatusOK || replay.RunID != a.RunID {
		t.Fatalf("replay: %d %+v, want run %s", s, replay, a.RunID)
	}
	after := h.run(b)
	if after.State != wire.RunActive || after.Version != before.Version {
		t.Fatalf("run B after the replay: %s v%d (was v%d)", after.State, after.Version, before.Version)
	}
	if ra := h.run(a.RunID); ra.State != wire.RunCanceled {
		t.Fatalf("run A after the replay: %s", ra.State)
	}
}

// A superseded run's attempt that still succeeds at the vendor is finalized
// and billed, but its leg stays canceled and it writes no cache entry.
func TestHub_SupersededRunLateSuccessWritesNoCacheNoGreen(t *testing.T) {
	h := newHarness(t)
	gha := h.hosted("gha", 50, linux)
	gha.Vendor().SetDefault(mock.Script{Duration: 10 * time.Minute, CancelUnsupported: true})
	h.start()
	ca := h.commit(map[string]string{".ciproxy.yaml": fastManifest})
	a := h.submit(ca, "fast", "feature/x")
	h.until("run A running", time.Second, h.legState(a, "fast", wire.LegRunning))
	b := h.submit(h.commit(map[string]string{"n": "b"}), "fast", "feature/x")
	h.until("run A's attempt to end", 10*time.Second, func() bool { return !h.attempts(a)[0].Live() })

	at := h.attempts(a)[0]
	if at.State != wire.AttemptPassed || at.CancelRequestedAt.IsZero() {
		t.Fatalf("run A attempt: %s, cancel requested %v", at.State, at.CancelRequestedAt)
	}
	ra := h.run(a)
	expectLeg(t, ra.Legs[0], wire.LegCanceled, wire.ReasonSuperseded)
	if ra.State != wire.RunCanceled {
		t.Fatalf("run A: %s", ra.State)
	}
	d, _ := h.db.GetRun(context.Background(), a)
	if _, ok, _ := h.db.LookupCache(context.Background(), "example-app", "fast", d.Legs[0].InputHash, h.clock.Now()); ok {
		t.Fatal("the superseded run's late success was cached")
	}
	_ = b
	gha.Vendor().SetDefault(mock.Script{})
	again := h.submit(ca, "fast", "feature/z")
	if run := h.finished(again); run.State != wire.RunPassed || run.Legs[0].Reason == wire.ReasonCached {
		t.Fatalf("rerun of A's commit: %s (%s): it must build again", run.State, run.Legs[0].Reason)
	}
}

// A user cancel is sent to the vendor once; the hub keeps polling until the
// build is physically terminal and bills its minutes.
func TestHub_CanceledAttemptObservedUntilTerminal_BillsMinutes(t *testing.T) {
	h := newHarness(t)
	gha := h.hosted("gha", 50, linux, metered(1000, 2, true))
	gha.Vendor().SetDefault(mock.Script{Duration: time.Hour, CancelDelay: 3 * time.Minute})
	h.start()
	r := h.submit(h.commit(map[string]string{".ciproxy.yaml": fastManifest}), "fast", "main")
	h.until("running", time.Second, h.legState(r, "fast", wire.LegRunning))
	h.clock.Advance(2 * time.Minute)
	settle()
	if s := h.call("POST", "/v1/runs/"+r+"/cancel", nil, nil); s != http.StatusOK {
		t.Fatalf("cancel: %d", s)
	}
	if run := h.run(r); run.State != wire.RunCanceled {
		t.Fatalf("run after cancel: %s", run.State)
	}
	at := h.attempts(r)[0]
	if !at.Live() || at.CancelRequestedAt.IsZero() {
		t.Fatalf("attempt right after cancel: %+v", at)
	}
	var st wire.Status
	h.call("GET", "/v1/status", nil, &st)
	if st.Providers[0].LiveAttempts != 1 {
		t.Fatalf("live attempts %d: a canceled attempt still running at the vendor counts", st.Providers[0].LiveAttempts)
	}
	h.until("vendor terminal", 10*time.Second, func() bool { return !h.attempts(r)[0].Live() })
	at = h.attempts(r)[0]
	wall := at.FinishedAt.Sub(at.StartedAt)
	if at.State != wire.AttemptCanceled || at.BilledMin < 10 || int(at.BilledMin)%2 != 0 || at.BilledMin > quota.Billed(wall, 2) {
		t.Fatalf("attempt %s billed %.0f (wall %v): want ceil(≥ 5m) × 2", at.State, at.BilledMin, wall)
	}
	if q := h.quotaRow("gha"); q.UsedMin != at.BilledMin || q.ReservedMin != 0 {
		t.Fatalf("ledger used %.0f reserved %.0f, want %.0f and 0", q.UsedMin, q.ReservedMin, at.BilledMin)
	}
}

func TestHub_CancelReleasesReservedQuota(t *testing.T) {
	h := newHarness(t)
	gha := h.hosted("gha", 50, linux, metered(1000, 1, true))
	gha.Vendor().SetDefault(mock.Script{Duration: time.Hour})
	h.start()
	r := h.submit(h.commit(map[string]string{".ciproxy.yaml": fastManifest}), "fast", "main")
	h.until("running", time.Second, h.legState(r, "fast", wire.LegRunning))
	if q := h.quotaRow("gha"); q.ReservedMin != 10 { // min(timeout 30m, 10m) × weight 1
		t.Fatalf("reserved %.1f, want 10", q.ReservedMin)
	}
	h.call("POST", "/v1/runs/"+r+"/cancel", nil, nil)
	h.until("vendor terminal", 5*time.Second, func() bool { return !h.attempts(r)[0].Live() })
	at := h.attempts(r)[0]
	if q := h.quotaRow("gha"); q.ReservedMin != 0 || q.UsedMin != at.BilledMin || at.State != wire.AttemptCanceled {
		t.Fatalf("after cancel: reserved %.1f used %.1f, attempt %s billed %.1f", q.ReservedMin, q.UsedMin, at.State, at.BilledMin)
	}
}
