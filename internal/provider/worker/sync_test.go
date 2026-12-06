package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SaadoGit/ciproxy/internal/provider"
	"github.com/SaadoGit/ciproxy/internal/store"
	"github.com/SaadoGit/ciproxy/internal/wire"
)

// sec is t as the store keeps it: unix seconds.
func sec(t time.Time) time.Time { return time.Unix(t.Unix(), 0) }

func wantExpiry(t *testing.T, e *env, id string, want time.Time) {
	t.Helper()
	if got := e.attempt(id).Attempt.LeaseExpiresAt; !got.Equal(sec(want)) {
		t.Fatalf("lease %s expires at %v, want %v", id, got, sec(want))
	}
}

func TestSync_AssignAckRenewExpire(t *testing.T) {
	e := newEnv(t, 20*time.Millisecond)
	w := e.worker(tokA, t0)
	if h := w.hello(); h.Session != 1 || h.LeaseTTLS != 45 {
		t.Fatalf("hello = %+v, want session 1, lease_ttl_s 45", h)
	}
	id := e.lease("r1", provA)
	wantExpiry(t, e, id, t0.Add(wire.LeaseExpiry)) // claim time + 60s until it is sent

	// Assign: the reply carries the lease with its declared secrets, bound to the session.
	e.clk.Advance(2*time.Second + 300*time.Millisecond)
	recv := e.clk.Now()
	rep := w.sync()
	if len(rep.Assign) != 1 || len(rep.Cancel) != 0 || len(rep.Unknown) != 0 {
		t.Fatalf("reply = %+v, want one assignment", rep)
	}
	as := rep.Assign[0]
	if as.LeaseID != id || as.Project != "example-app" || as.Commit != commitSHA || as.Job.Name != jobName ||
		as.Platform != "linux/arm64" || as.TimeoutS != 1800 || !reflect.DeepEqual(as.Secrets, map[string]string{secretName: secretValue}) {
		t.Fatalf("assignment = %+v", as)
	}
	a := e.attempt(id).Attempt
	if a.SessionEpoch != 1 || a.LeaseAcked {
		t.Fatalf("sent lease: epoch %d acked %v, want 1 and false", a.SessionEpoch, a.LeaseAcked)
	}
	wantExpiry(t, e, id, recv.Add(wire.LeaseExpiry))

	// Ack: listing the lease acknowledges and renews it; nothing is sent again.
	e.clk.Advance(5 * time.Second)
	recv = e.clk.Now()
	if rep := w.sync(wire.LeaseReport{ID: id, State: wire.LeaseStarting}); len(rep.Assign)+len(rep.Cancel)+len(rep.Unknown) != 0 {
		t.Fatalf("reply after ack = %+v, want empty", rep)
	}
	if a := e.attempt(id).Attempt; !a.LeaseAcked {
		t.Fatal("listed lease not acknowledged")
	}
	wantExpiry(t, e, id, recv.Add(wire.LeaseExpiry))

	// Renew while running: the leg goes running and Poll says so.
	e.clk.Advance(30 * time.Second)
	recv = e.clk.Now()
	w.sync(running(id)...)
	wantExpiry(t, e, id, recv.Add(wire.LeaseExpiry))
	d := e.attempt(id)
	if d.Leg.State != wire.LegRunning || !d.Attempt.StartedAt.Equal(sec(recv)) {
		t.Fatalf("leg %s started %v, want running at %v", d.Leg.State, d.Attempt.StartedAt, sec(recv))
	}
	p := e.adapter(provA)
	if pr, err := p.Poll(t.Context(), provider.Handle{ExternalID: id}); err != nil || pr.Phase != provider.PhaseRunning {
		t.Fatalf("Poll = %+v, %v; want running", pr, err)
	}

	// Expire: no sync for longer than the lease; the hub's timer fires.
	armed := e.attempt(id).Attempt.LeaseExpiresAt
	e.clk.Set(armed.Add(time.Second))
	ok(t, e.db.ExpireLease(t.Context(), id, armed, e.clk.Now()))
	rep = w.sync(running(id)...)
	if !slices.Equal(rep.Unknown, []string{id}) || len(rep.Assign) != 0 {
		t.Fatalf("reply after expiry = %+v, want unknown [%s]", rep, id)
	}
	if a := e.attempt(id).Attempt; a.State != wire.AttemptLost || !a.LeaseExpiresAt.Equal(armed) {
		t.Fatalf("expired lease = %s expiring %v; want lost, unchanged at %v", a.State, a.LeaseExpiresAt, armed)
	}
	if pr, err := p.Poll(t.Context(), provider.Handle{ExternalID: id}); err != nil || pr.Phase != provider.PhaseInfraError || pr.FinishedAt.IsZero() {
		t.Fatalf("Poll of a lost lease = %+v, %v; want infra_error, finished", pr, err)
	}
}

func TestSync_OneHeldPerSession(t *testing.T) {
	e := newEnv(t, wire.SyncHold) // only a release, a wake or a hello ends a hold within the 5s waits
	w := e.worker(tokA, t0)
	w.hello()

	first := w.syncAsync(w.session)
	held1 := e.heldWaiter(provA, nil)

	// A newer sync of the session releases the older one, which answers at
	// once with the current (empty) state.
	second := w.syncAsync(w.session)
	r1 := await(t, first, "the released sync")
	if rep := decodeSync(t, r1); len(rep.Assign)+len(rep.Cancel)+len(rep.Unknown) != 0 || rep.Session != 1 {
		t.Fatalf("released sync = %+v", rep)
	}
	held2 := e.heldWaiter(provA, held1)

	// The claim commits, Dispatch wakes the held sync, the reply carries the lease.
	e.submit("r1", testJob())
	e.claim("r1", "a-r1", provA)
	if _, err := e.adapter(provA).Dispatch(t.Context(), provider.DispatchRequest{AttemptID: "a-r1"}); err != nil {
		t.Fatal(err)
	}
	rep := decodeSync(t, await(t, second, "the woken sync"))
	if len(rep.Assign) != 1 || rep.Assign[0].LeaseID != "a-r1" {
		t.Fatalf("woken sync = %+v, want the new lease", rep)
	}

	// A hello (new boot) ends the old session: its held sync answers 409.
	third := w.syncAsync(w.session, running("a-r1")...)
	e.heldWaiter(provA, held2)
	w2 := e.worker(tokA, t0.Add(time.Second))
	w2.hello()
	r3 := await(t, third, "the held sync of the old session")
	if r3.status != http.StatusConflict || r3.errBody(t).Code != wire.CodeStale || r3.errBody(t).BootID != w2.boot {
		t.Fatalf("old session's held sync = %d %s, want 409 stale with the new boot ID", r3.status, r3.body)
	}
	e.srv.mu.Lock()
	n := len(e.srv.held)
	e.srv.mu.Unlock()
	if n != 0 {
		t.Fatalf("%d held syncs left after every request answered", n)
	}
}

func TestLease_LostAssignReplyIsReplayed(t *testing.T) {
	e := newEnv(t, 20*time.Millisecond)
	w := e.worker(tokA, t0)
	w.hello()
	// A lost hello reply: the same boot ID gets the same session back.
	if again := w.hello(); again.Session != 1 {
		t.Fatalf("repeated hello = session %d, want 1", again.Session)
	}
	id := e.lease("r1", provA)

	lost := w.sync() // this reply never reaches the worker
	e.clk.Advance(3 * time.Second)
	recv := e.clk.Now()
	replay := w.sync() // the worker lists nothing: it never saw the lease
	if len(lost.Assign) != 1 || !reflect.DeepEqual(lost.Assign, replay.Assign) {
		t.Fatalf("replayed assignment %+v differs from the lost one %+v", replay.Assign, lost.Assign)
	}
	wantExpiry(t, e, id, recv.Add(wire.LeaseExpiry))

	if rep := w.sync(wire.LeaseReport{ID: id, State: wire.LeaseStarting}); len(rep.Assign) != 0 {
		t.Fatalf("assignment repeated after the worker listed it: %+v", rep)
	}
	if a := e.attempt(id).Attempt; !a.LeaseAcked || a.SessionEpoch != 1 || !a.Live() {
		t.Fatalf("lease after ack = %+v", a)
	}
}

func TestLease_ExpiryRacesRenewal(t *testing.T) {
	e := newEnv(t, 5*time.Millisecond)
	w := e.worker(tokA, t0)
	w.hello()

	t.Run("RenewalFirst", func(t *testing.T) {
		id := e.lease("first", provA)
		w.acquire(id)
		armed := e.attempt(id).Attempt.LeaseExpiresAt
		e.clk.Set(armed.Add(-time.Second))
		w.sync(running(id)...)
		if err := e.db.ExpireLease(t.Context(), id, armed, armed); !errors.Is(err, store.ErrStale) {
			t.Fatalf("ExpireLease after a renewal = %v, want ErrStale", err)
		}
		if a := e.attempt(id).Attempt; !a.Live() {
			t.Fatalf("renewed lease ended %s", a.State)
		}
	})

	t.Run("ExpiryFirst", func(t *testing.T) {
		id := e.lease("second", provA)
		w.acquire(id)
		armed := e.attempt(id).Attempt.LeaseExpiresAt
		e.clk.Set(armed)
		ok(t, e.db.ExpireLease(t.Context(), id, armed, armed))
		if rep := w.sync(running(id)...); !slices.Equal(rep.Unknown, []string{id}) {
			t.Fatalf("renewal after expiry = %+v, want unknown", rep)
		}
		a := e.attempt(id).Attempt
		if a.State != wire.AttemptLost || !a.LeaseExpiresAt.Equal(armed) || a.LeaseAcked != true {
			t.Fatalf("expired lease = %+v", a)
		}
		// The job's late result is fenced and recorded (§4.2 last bullet).
		wantStatus(t, w.postResult(id, result(id, wire.OutcomePassed, 0)), http.StatusConflict, "late result")
		if a := e.attempt(id).Attempt; a.State != wire.AttemptLost || a.ErrMsg == "" {
			t.Fatalf("late result changed the lost attempt: %+v", a)
		}
	})

	// Both at once: exactly one wins, and the two views agree.
	t.Run("Concurrent", func(t *testing.T) {
		for i := range 15 {
			id := e.lease("race"+string(rune('a'+i)), provA)
			w.acquire(id)
			armed := e.attempt(id).Attempt.LeaseExpiresAt
			e.clk.Set(armed)
			syncDone := w.syncAsync(w.session, running(id)...)
			expired := async(func() error { return e.db.ExpireLease(context.Background(), id, armed, armed) })
			rep := decodeSync(t, await(t, syncDone, "racing sync"))
			expErr := await(t, expired, "racing expiry")
			lost := e.attempt(id).Attempt.State == wire.AttemptLost
			switch {
			case expErr == nil:
				if !lost || !slices.Equal(rep.Unknown, []string{id}) {
					t.Fatalf("expiry won, but lost=%v reply=%+v", lost, rep)
				}
			case errors.Is(expErr, store.ErrStale):
				if lost || len(rep.Unknown) != 0 {
					t.Fatalf("renewal won, but lost=%v reply=%+v", lost, rep)
				}
			default:
				t.Fatal(expErr)
			}
		}
	})
}

func TestLease_OldBootHelloAfterNewBootRejected(t *testing.T) {
	e := newEnv(t, 5*time.Millisecond)
	older := e.worker(tokA, t0)
	newer := e.worker(tokA, t0.Add(time.Second))
	newer.hello()
	id := e.lease("r1", provA)
	newer.acquire(id)

	r := older.rawSync(0) // a delayed hello from a dead boot
	if r.status != http.StatusConflict || r.errBody(t).Code != wire.CodeStale || r.errBody(t).BootID != newer.boot {
		t.Fatalf("old boot hello = %d %s, want 409 stale with the stored boot ID", r.status, r.body)
	}
	wk, err := e.db.GetWorker(t.Context(), provA)
	ok(t, err)
	if wk.BootID != newer.boot || wk.SessionEpoch != 1 {
		t.Fatalf("worker row after an old hello = boot %s epoch %d", wk.BootID, wk.SessionEpoch)
	}
	if a := e.attempt(id).Attempt; !a.Live() {
		t.Fatalf("old hello ended the current session's lease: %s", a.State)
	}
	// A stale normal sync is fenced too, and the current session goes on.
	older.session = 7
	wantStatus(t, older.rawSync(7), http.StatusConflict, "sync of an unknown session")
	newer.sync(running(id)...)
}

// TestLease_HubExpiryNeverPrecedesWorkerDeadline checks I6 on the fake clock:
// for every ordering of send, receive, hold and claim, the worker's deadline
// (its send time + lease_ttl_s) falls strictly before the hub's
// lease_expires_at, including a lease first delivered in a reply.
func TestLease_HubExpiryNeverPrecedesWorkerDeadline(t *testing.T) {
	check := func(t *testing.T, e *env, id string, send time.Time, rep wire.SyncResponse) {
		t.Helper()
		deadline := send.Add(time.Duration(rep.LeaseTTLS) * time.Second)
		hub := e.attempt(id).Attempt.LeaseExpiresAt
		if !deadline.Before(hub) {
			t.Fatalf("worker deadline %v does not precede the hub's expiry %v", deadline, hub)
		}
	}
	// The worker sends at a sub-second instant; the hub receives after delay.
	sendAt := func(e *env, base time.Time, frac, delay time.Duration) time.Time {
		send := base.Add(frac)
		e.clk.Set(send.Add(delay))
		return send
	}
	fracs := []time.Duration{0, 999 * time.Millisecond}
	delays := []time.Duration{0, 400 * time.Millisecond, 1500 * time.Millisecond, 9900 * time.Millisecond}

	t.Run("ListedLease", func(t *testing.T) {
		e := newEnv(t, time.Millisecond)
		w := e.worker(tokA, t0)
		w.hello()
		id := e.lease("r1", provA)
		w.acquire(id)
		base := t0
		for _, f := range fracs {
			for _, d := range delays {
				base = base.Add(20 * time.Second)
				send := sendAt(e, base, f, d)
				check(t, e, id, send, w.sync(running(id)...))
			}
		}
	})

	t.Run("DeliveredInReply", func(t *testing.T) {
		e := newEnv(t, time.Millisecond)
		w := e.worker(tokA, t0)
		w.hello()
		for i, f := range fracs {
			for j, d := range delays {
				run := "r" + string(rune('a'+i)) + string(rune('a'+j))
				claimAt := e.clk.Now()
				e.lease(run, provA)
				// Sent late in the claim's minute: claim + 60s alone would
				// expire before the worker's deadline (send + 45s).
				send := sendAt(e, claimAt.Add(40*time.Second), f, d)
				rep := w.sync()
				if len(rep.Assign) != 1 {
					t.Fatalf("no assignment: %+v", rep)
				}
				check(t, e, rep.Assign[0].LeaseID, send, rep)
				w.sync(running(rep.Assign[0].LeaseID)...)
			}
		}
	})

	t.Run("DeliveredInHeldReply", func(t *testing.T) {
		e := newEnv(t, wire.SyncHold)
		w := e.worker(tokA, t0)
		w.hello()
		var prev *waiter
		for i, d := range delays {
			for j, held := range []time.Duration{0, 5 * time.Second, wire.SyncHold - time.Second} {
				run := "h" + string(rune('a'+i)) + string(rune('a'+j))
				send := sendAt(e, e.clk.Now().Add(time.Minute), 999*time.Millisecond, d)
				pending := w.syncAsync(w.session)
				prev = e.heldWaiter(provA, prev)
				e.clk.Advance(held) // the claim commits while the sync is held
				e.submit(run, testJob())
				e.claim(run, "a-"+run, provA)
				_, err := e.adapter(provA).Dispatch(t.Context(), provider.DispatchRequest{AttemptID: "a-" + run})
				ok(t, err)
				rep := decodeSync(t, await(t, pending, "held sync"))
				if len(rep.Assign) != 1 {
					t.Fatalf("held sync woke without the lease: %+v", rep)
				}
				check(t, e, "a-"+run, send, rep)
				// End it with a result, so the next sync has nothing to
				// replay and is held again.
				wantStatus(t, w.postResult("a-"+run, result("a-"+run, wire.OutcomePassed, 0)), http.StatusOK, "result")
			}
		}
	})

	// The reviewer's race: sync1 is held from r1; sync2, received at
	// r2 = r1 + hold − ε, releases it, and the two replies are computed in
	// either order around a claim. Whichever reply the worker reads, its
	// deadline (that sync's send time + lease_ttl_s) precedes the final
	// lease_expires_at, also when the older reply's SendLease runs last and
	// moves the expiry back to r1 + 60s. This holds because the server
	// clamps the hold to wire.SyncHold, below the 15s margin; it does not
	// rely on SendLease never lowering the expiry.
	t.Run("ReleasedReplyRace", func(t *testing.T) {
		const eps = time.Millisecond
		e := newEnv(t, 20*time.Second) // asks for more than the margin allows
		if e.srv.opt.Hold != wire.SyncHold {
			t.Fatalf("hold = %v, want it clamped to %v", e.srv.opt.Hold, wire.SyncHold)
		}
		hold := e.srv.opt.Hold
		w := e.worker(tokA, t0)
		w.hello()
		ctx := context.Background()

		// Both computation orders, driven directly so the order is certain.
		for i, olderLast := range []bool{true, false} {
			run := "order" + string(rune('a'+i))
			r1 := e.clk.Now().Add(time.Minute)
			r2 := r1.Add(hold - eps)
			e.clk.Set(r1)
			id := e.lease(run, provA) // claimed while sync1 is held
			e.clk.Set(r2)
			first, second := r2, r1
			if !olderLast {
				first, second = r1, r2
			}
			repA, err := e.srv.reply(ctx, provA, w.session, first, nil)
			ok(t, err)
			repB, err := e.srv.reply(ctx, provA, w.session, second, nil)
			ok(t, err)
			for _, rr := range []struct {
				send time.Time
				rep  wire.SyncResponse
			}{{first, repA}, {second, repB}} {
				if len(rr.rep.Assign) != 1 {
					t.Fatalf("order %d: reply without the lease: %+v", i, rr.rep)
				}
				check(t, e, id, rr.send, rr.rep)
			}
			// Ended by a result: an acknowledging sync would be held.
			wantStatus(t, w.postResult(id, result(id, wire.OutcomePassed, 0)), http.StatusOK, "result")
		}

		// The same race over HTTP, in whatever order the handlers run.
		var prev *waiter
		for i := range 10 {
			run := "http" + string(rune('a'+i))
			r1 := e.clk.Now().Add(time.Minute)
			e.clk.Set(r1)
			sync1 := w.syncAsync(w.session)
			prev = e.heldWaiter(provA, prev)
			id := e.lease(run, provA) // no Dispatch: sync1 stays held
			r2 := r1.Add(hold - eps)
			e.clk.Set(r2)
			sync2 := w.syncAsync(w.session)
			rep1 := decodeSync(t, await(t, sync1, "released sync"))
			rep2 := decodeSync(t, await(t, sync2, "newer sync"))
			for _, rr := range []struct {
				send time.Time
				rep  wire.SyncResponse
			}{{r1, rep1}, {r2, rep2}} {
				if slices.ContainsFunc(rr.rep.Assign, func(a wire.Assignment) bool { return a.LeaseID == id }) {
					check(t, e, id, rr.send, rr.rep)
				}
			}
			wantStatus(t, w.postResult(id, result(id, wire.OutcomePassed, 0)), http.StatusOK, "result")
		}
	})

	t.Run("ReplayedAfterLostReply", func(t *testing.T) {
		e := newEnv(t, time.Millisecond)
		w := e.worker(tokA, t0)
		w.hello()
		id := e.lease("r1", provA)
		w.sync() // lost
		for _, d := range delays {
			send := sendAt(e, e.clk.Now().Add(7*time.Second), 999*time.Millisecond, d)
			rep := w.sync()
			if len(rep.Assign) != 1 {
				t.Fatalf("lease not replayed: %+v", rep)
			}
			check(t, e, id, send, rep)
		}
	})
}

func TestHub_RestartReconcilesRunningAndUnknownLeases(t *testing.T) {
	e := newEnv(t, 5*time.Millisecond)
	w := e.worker(tokA, t0)
	w.hello()
	runningID := e.lease("r1", provA)
	w.acquire(runningID)
	w.sync(running(runningID)...)
	sentID := e.lease("r2", provA)
	w.sync(running(runningID)...) // delivers r2; its ack is lost with the hub
	endedID := e.lease("r3", provA)
	w.acquire(endedID)
	// While the hub is down a lease ends on its side (its timer fired before
	// the crash); the worker still runs it.
	armed := e.attempt(endedID).Attempt.LeaseExpiresAt
	e.clk.Set(armed)
	ok(t, e.db.ExpireLease(t.Context(), endedID, armed, armed))

	e.clk.Advance(20 * time.Second)
	e.restart()
	for _, id := range []string{runningID, sentID} {
		wantExpiry(t, e, id, e.clk.Now().Add(wire.LeaseExpiry))
	}

	// The worker keeps its session (no hello) and reports what it runs.
	e.clk.Advance(10 * time.Second)
	recv := e.clk.Now()
	rep := w.sync(append(running(runningID, endedID), wire.LeaseReport{ID: "ghost-lease", State: wire.LeaseStarting})...)
	if rep.Session != 1 {
		t.Fatalf("session after hub restart = %d, want 1", rep.Session)
	}
	if !slices.Equal(rep.Unknown, []string{endedID, "ghost-lease"}) {
		t.Fatalf("unknown = %v, want [%s ghost-lease]", rep.Unknown, endedID)
	}
	if len(rep.Assign) != 1 || rep.Assign[0].LeaseID != sentID {
		t.Fatalf("assign = %+v, want the unacknowledged %s replayed", rep.Assign, sentID)
	}
	wantExpiry(t, e, runningID, recv.Add(wire.LeaseExpiry))

	// The restarted hub's runner reconciles and polls through a new adapter.
	p := e.adapter(provA)
	hs, err := p.Reconcile(t.Context(), provider.DispatchRequest{AttemptID: runningID})
	if err != nil || len(hs) != 1 || hs[0].ExternalID != runningID {
		t.Fatalf("Reconcile = %v, %v", hs, err)
	}
	if pr, err := p.Poll(t.Context(), hs[0]); err != nil || pr.Phase != provider.PhaseRunning {
		t.Fatalf("Poll = %+v, %v; want running", pr, err)
	}
	if rep := w.sync(running(runningID, sentID)...); len(rep.Assign)+len(rep.Unknown) != 0 {
		t.Fatalf("steady state after restart = %+v", rep)
	}
	if a := e.attempt(sentID).Attempt; !a.LeaseAcked || !a.Live() {
		t.Fatalf("replayed lease not acknowledged: %+v", a)
	}
}

func TestSync_CancelForListedLeaseIsHeld(t *testing.T) {
	e := newEnv(t, wire.SyncHold)
	w := e.worker(tokA, t0)
	w.hello()
	id := e.lease("r1", provA)
	if rep := w.sync(); len(rep.Assign) != 1 { // delivered; the next sync acknowledges it
		t.Fatalf("lease not delivered: %+v", rep)
	}

	// A held sync listing the lease learns of the cancel at once: the cancel
	// commits, the runner's Cancel wakes the sync.
	first := w.syncAsync(w.session, running(id)...)
	held := e.heldWaiter(provA, nil)
	ok(t, e.db.RequestAttemptCancel(t.Context(), id, e.clk.Now()))
	ok(t, e.adapter(provA).Cancel(t.Context(), provider.Handle{ExternalID: id}))
	if rep := decodeSync(t, await(t, first, "woken sync")); !slices.Equal(rep.Cancel, []string{id}) {
		t.Fatalf("woken sync = %+v, want cancel [%s]", rep, id)
	}

	// The worker is stopping the job and lists it again: the reply would
	// only repeat the cancel, so it is held, not answered at once.
	second := w.syncAsync(w.session, running(id)...)
	held = e.heldWaiter(provA, held)
	select {
	case r := <-second:
		t.Fatalf("a sync repeating a known cancel answered at once: %d %s", r.status, r.body)
	default:
	}
	// A sync that does not list the lease is told at once, and its arrival
	// releases the held one, which answers with the cancel too.
	if rep := w.sync(); !slices.Equal(rep.Cancel, []string{id}) {
		t.Fatalf("sync not listing the lease = %+v, want cancel [%s]", rep, id)
	}
	if rep := decodeSync(t, await(t, second, "released sync")); !slices.Equal(rep.Cancel, []string{id}) {
		t.Fatalf("released sync = %+v, want cancel [%s]", rep, id)
	}
}

func TestChanged_CalledAfterCommits(t *testing.T) {
	e := newEnv(t, 5*time.Millisecond)
	w := e.worker(tokA, t0)
	step := func(what string, f func()) {
		t.Helper()
		before := e.changes.Load()
		f()
		if e.changes.Load() == before {
			t.Fatalf("Changed not called after %s", what)
		}
	}
	step("a hello", func() { w.hello() })
	id := e.lease("r1", provA)
	step("a sync that sends a lease", func() { w.sync() })
	step("a sync that acknowledges it", func() { w.sync(running(id)...) })
	step("a log accept", func() { wantStatus(t, w.postLog(id, 0, "out\n", false), http.StatusOK, "log") })
	step("an artifact upload", func() { wantStatus(t, w.putArtifact(id, "out/a.txt", "a"), http.StatusNoContent, "artifact") })
	// Each Changed call records whether the hub would now see the attempt
	// final: the finalize itself must be followed by a call.
	var sawFinal, sawLost atomic.Bool
	watch := func() {
		if d, err := e.db.GetAttempt(context.Background(), id); err == nil && d.Attempt.State == wire.AttemptPassed {
			sawFinal.Store(true)
		}
	}
	e.onChange.Store(&watch)
	wantStatus(t, w.postResult(id, result(id, wire.OutcomePassed, 0)), http.StatusOK, "result")
	if !sawFinal.Load() {
		t.Fatal("Changed not called after the result finalize")
	}
	// A new boot: the hello bumps the epoch and loses the old session's lease.
	id2 := e.lease("r2", provA)
	w.acquire(id2)
	old := *w
	watchLost := func() {
		if d, err := e.db.GetAttempt(context.Background(), id2); err == nil && d.Attempt.State == wire.AttemptLost {
			sawLost.Store(true)
		}
	}
	e.onChange.Store(&watchLost)
	e.worker(tokA, t0.Add(time.Second)).hello()
	if !sawLost.Load() {
		t.Fatal("Changed not called after the hello that lost the old session's lease")
	}
	e.onChange.Store(nil)
	step("a stale result record", func() {
		wantStatus(t, old.postResult(id2, result(id2, wire.OutcomePassed, 0)), http.StatusConflict, "stale result")
	})
	// A fenced call commits nothing and tells the hub nothing.
	before := e.changes.Load()
	wantStatus(t, old.postLog(id2, 0, "late\n", false), http.StatusConflict, "stale log")
	if e.changes.Load() != before {
		t.Fatal("Changed called after a call that committed nothing")
	}
}

// A sync held when the hub stops must not come back as an empty 200: a
// worker would count it as a successful sync and move its self-fence
// deadline (I6). It answers 503 unavailable.
func TestSync_HeldSyncAnswers503WhenHubStops(t *testing.T) {
	e := newEnv(t, wire.SyncHold)
	w := e.worker(tokA, t0)
	w.hello()
	body, err := json.Marshal(w.syncReq(w.session, nil))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequestWithContext(ctx, "POST", "/v1/worker/sync", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+tokA)
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() { e.srv.Handler().ServeHTTP(rec, req); close(done) }()
	e.heldWaiter(provA, nil) // the sync is held
	cancel()                 // the hub stops (its base context ends)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the held sync did not end with its context")
	}
	var eb wire.ErrorBody
	if rec.Code != http.StatusServiceUnavailable || json.Unmarshal(rec.Body.Bytes(), &eb) != nil || eb.Code != wire.CodeUnavailable {
		t.Fatalf("held sync on stop = %d %q, want 503 unavailable", rec.Code, rec.Body.String())
	}
}
