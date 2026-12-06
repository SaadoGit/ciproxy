package store

import (
	"errors"
	"sync"
	"testing"

	"github.com/SaadoGit/ciproxy/internal/wire"
)

// Worker sessions and fenced leases (DESIGN §5.2) and log cursors (§5.5).

func hello(t *testing.T, db *DB, boot string) Worker {
	t.Helper()
	w, err := db.WorkerHello(testCtx(t), Hello{ProviderID: worker, BootID: boot, Version: "0.1.0",
		Caps: wire.WorkerCaps{OS: "linux", Arch: "arm64", Docker: true, Tags: []string{"rust"}, Slots: 2},
		Load: wire.WorkerLoad{CPU: 0.4, MemFreeMB: 9000, DiskFreeMB: 80000, Accepting: true}, Now: t0})
	if err != nil {
		t.Fatalf("WorkerHello(%s): %v", boot, err)
	}
	return w
}

// workerLease claims leg a of a fresh run for the worker, lease armed at at(60).
func workerLease(t *testing.T, db *DB, runID, attempt string) LeaseFence {
	t.Helper()
	submit(t, db, runSpec(runID, job("a")))
	c := claimIn(legID(runID, "a"), attempt, worker)
	c.LeaseExpiresAt, c.Capacity = at(60), 100 // race loops keep many leases live
	_, err := db.ClaimLeg(testCtx(t), c)
	ok(t, err)
	dispatch(t, db, attempt)
	return LeaseFence{AttemptID: attempt, ProviderID: worker, Epoch: 1}
}

func TestStore_SendLease_BindsEpoch(t *testing.T) {
	db, _ := openTemp(t)
	hello(t, db, "boot-1")
	f := workerLease(t, db, "r1", "att1")
	if a := getAttempt(t, db, "att1"); a.SessionEpoch != 0 || !a.LeaseExpiresAt.Equal(at(60)) {
		t.Fatalf("claimed lease = epoch %d expiry %v", a.SessionEpoch, a.LeaseExpiresAt)
	}
	ok(t, db.SendLease(testCtx(t), f, at(70), at(10)))
	ok(t, db.SendLease(testCtx(t), f, at(75), at(15))) // repeated until a sync lists it
	a := getAttempt(t, db, "att1")
	if a.SessionEpoch != 1 || !a.LeaseExpiresAt.Equal(at(75)) || a.LeaseAcked {
		t.Fatalf("sent lease = %+v", a)
	}
}

// An older, released sync's reply can be computed after a newer one: the
// lease expiry must never move earlier, or the hub could expire a lease
// before the deadline of the reply the worker actually read (I6).
func TestStore_SendLease_NeverLowersExpiry(t *testing.T) {
	db, _ := openTemp(t)
	hello(t, db, "boot-1")
	f := workerLease(t, db, "r1", "att1")
	ok(t, db.SendLease(testCtx(t), f, at(78), at(18))) // newer sync's reply first
	ok(t, db.SendLease(testCtx(t), f, at(60), at(0)))  // older sync's reply second
	if a := getAttempt(t, db, "att1"); !a.LeaseExpiresAt.Equal(at(78)) {
		t.Fatalf("SendLease lowered the expiry to %v, want %v", a.LeaseExpiresAt, at(78))
	}
	ok(t, db.RenewLease(testCtx(t), f, at(90)))
	ok(t, db.RenewLease(testCtx(t), f, at(80))) // a delayed renewal
	if a := getAttempt(t, db, "att1"); !a.LeaseExpiresAt.Equal(at(90)) {
		t.Fatalf("RenewLease lowered the expiry to %v, want %v", a.LeaseExpiresAt, at(90))
	}
}

func TestStore_SendLease_RefusesExpiredLease(t *testing.T) {
	db, _ := openTemp(t)
	hello(t, db, "boot-1")
	f := workerLease(t, db, "r1", "att1")
	stale(t, db.SendLease(testCtx(t), f, at(120), at(60))) // expiry == now: expired
	submit(t, db, runSpec("r2", job("a")))
	claim(t, db, legID("r2", "a"), "hosted-att") // no lease at all
	stale(t, db.SendLease(testCtx(t), LeaseFence{AttemptID: "hosted-att", ProviderID: hosted, Epoch: 1}, at(70), t0))
}

func TestStore_SendLease_RefusesOtherEpochOrProvider(t *testing.T) {
	db, _ := openTemp(t)
	hello(t, db, "boot-1")
	f := workerLease(t, db, "r1", "att1")
	other := f
	other.Epoch = 2 // not the worker's current session
	stale(t, db.SendLease(testCtx(t), other, at(70), t0))
	other = f
	other.ProviderID = "linux-1"
	stale(t, db.SendLease(testCtx(t), other, at(70), t0))
	ok(t, db.SendLease(testCtx(t), f, at(70), t0))

	// Once bound to epoch 1, a send for a later epoch is refused.
	_, err := db.write.ExecContext(testCtx(t), `UPDATE workers SET session_epoch = 2`)
	ok(t, err)
	other = f
	other.Epoch = 2
	stale(t, db.SendLease(testCtx(t), other, at(80), t0))
}

func TestStore_SendLease_RefusesAckedLease(t *testing.T) {
	db, _ := openTemp(t)
	hello(t, db, "boot-1")
	f := workerLease(t, db, "r1", "att1")
	ok(t, db.SendLease(testCtx(t), f, at(70), t0))
	ok(t, db.RenewLease(testCtx(t), f, at(80)))
	stale(t, db.SendLease(testCtx(t), f, at(90), t0))
}

func TestStore_SendLease_RefusesCanceledAttempt(t *testing.T) {
	db, _ := openTemp(t)
	hello(t, db, "boot-1")
	sent := workerLease(t, db, "r1", "sent")
	ok(t, db.SendLease(testCtx(t), sent, at(70), t0))
	unsent := workerLease(t, db, "r2", "unsent")
	ok(t, db.RequestCancel(testCtx(t), "r1", wire.CancelUser, at(10)))
	ok(t, db.RequestCancel(testCtx(t), "r2", wire.CancelUser, at(10)))

	stale(t, db.SendLease(testCtx(t), unsent, at(80), at(11)))
	stale(t, db.SendLease(testCtx(t), sent, at(80), at(11)))
	// A lease the worker already holds is still renewed while it stops the job.
	ok(t, db.RenewLease(testCtx(t), sent, at(80)))

	// The never-sent lease runs out at its claim-time expiry; the leg stays canceled.
	ok(t, db.ExpireLease(testCtx(t), "unsent", at(60), at(61)))
	if a := getAttempt(t, db, "unsent"); a.State != wire.AttemptLost {
		t.Fatalf("unsent attempt = %s, want lost", a.State)
	}
	if l := getLeg(t, db, legID("r2", "a")); l.State != wire.LegCanceled || l.Reason != wire.ReasonUser {
		t.Fatalf("leg = %s/%s, want canceled (user)", l.State, l.Reason)
	}
}

func TestStore_RenewLease_AcksAndMovesExpiry(t *testing.T) {
	db, _ := openTemp(t)
	hello(t, db, "boot-1")
	f := workerLease(t, db, "r1", "att1")
	stale(t, db.RenewLease(testCtx(t), f, at(80))) // never sent: epoch 0 does not match
	ok(t, db.SendLease(testCtx(t), f, at(70), t0))
	ok(t, db.RenewLease(testCtx(t), f, at(80)))
	if a := getAttempt(t, db, "att1"); !a.LeaseAcked || !a.LeaseExpiresAt.Equal(at(80)) {
		t.Fatalf("renewed lease = %+v", a)
	}
	wrong := f
	wrong.Epoch = 3
	stale(t, db.RenewLease(testCtx(t), wrong, at(90)))
	ok(t, db.FinalizeAttempt(testCtx(t), fin("att1", wire.AttemptPassed)))
	stale(t, db.RenewLease(testCtx(t), f, at(90)))
}

func TestStore_ExpireLease_ArmedValueGuard(t *testing.T) {
	db, _ := openTemp(t)
	hello(t, db, "boot-1")
	f := workerLease(t, db, "r1", "att1")
	ok(t, db.SendLease(testCtx(t), f, at(70), t0))
	stale(t, db.ExpireLease(testCtx(t), "att1", at(60), at(71))) // armed before the send moved it
	ok(t, db.ExpireLease(testCtx(t), "att1", at(70), at(71)))
	a := getAttempt(t, db, "att1")
	if a.State != wire.AttemptLost || a.ErrClass != wire.ErrClassTransient || a.BilledMin != 0 || !a.FinishedAt.Equal(at(71)) {
		t.Fatalf("expired attempt = %+v, want lost with class transient (R6-1)", a)
	}
	if l := getLeg(t, db, legID("r1", "a")); l.State != wire.LegQueued || l.ExcludedProvider != worker {
		t.Fatalf("leg = %+v, want requeued excluding the worker", l)
	}
	stale(t, db.ExpireLease(testCtx(t), "att1", at(70), at(72)))
}

func TestStore_ExpireLease_RenewalFirstMakesItStale(t *testing.T) {
	db, _ := openTemp(t)
	hello(t, db, "boot-1")
	f := workerLease(t, db, "r1", "att1")
	ok(t, db.SendLease(testCtx(t), f, at(70), t0))
	ok(t, db.RenewLease(testCtx(t), f, at(130)))
	stale(t, db.ExpireLease(testCtx(t), "att1", at(70), at(71)))
	if a := getAttempt(t, db, "att1"); !a.Live() {
		t.Fatalf("attempt = %s, want live after a renewal won", a.State)
	}

	// Real races: exactly one of the two takes effect.
	for i := range 20 {
		runID := "race" + string(rune('a'+i))
		att := "att-" + runID
		g := workerLease(t, db, runID, att)
		ok(t, db.SendLease(testCtx(t), g, at(70), t0))
		var renewErr, expireErr error
		var wg sync.WaitGroup
		start := make(chan struct{})
		wg.Add(2)
		go func() { defer wg.Done(); <-start; renewErr = db.RenewLease(testCtx(t), g, at(130)) }()
		go func() { defer wg.Done(); <-start; expireErr = db.ExpireLease(testCtx(t), att, at(70), at(71)) }()
		close(start)
		wg.Wait()
		a := getAttempt(t, db, att)
		switch {
		case renewErr == nil && errors.Is(expireErr, ErrStale):
			if !a.Live() || !a.LeaseExpiresAt.Equal(at(130)) {
				t.Fatalf("%s: renewal won but attempt = %+v", runID, a)
			}
		case expireErr == nil && errors.Is(renewErr, ErrStale):
			if a.State != wire.AttemptLost {
				t.Fatalf("%s: expiry won but attempt = %s", runID, a.State)
			}
		default:
			t.Fatalf("%s: renew %v, expire %v; want exactly one to succeed", runID, renewErr, expireErr)
		}
	}
}

func TestStore_AcceptLog_OffsetGuard(t *testing.T) {
	db, _ := openTemp(t)
	hello(t, db, "boot-1")
	f := workerLease(t, db, "r1", "att1")
	ok(t, db.SendLease(testCtx(t), f, at(70), t0))
	ctx := testCtx(t)
	ok(t, db.AcceptLog(ctx, LogAppend{Fence: f, RawOffset: 0, NewRawOffset: 100, NewPublicBytes: 90}))
	stale(t, db.AcceptLog(ctx, LogAppend{Fence: f, RawOffset: 0, NewRawOffset: 100, NewPublicBytes: 90})) // replayed chunk
	stale(t, db.AcceptLog(ctx, LogAppend{Fence: f, RawOffset: 150, NewRawOffset: 200, NewPublicBytes: 180}))
	if a := getAttempt(t, db, "att1"); a.RawInputOffset != 100 || a.PublicLogBytes != 90 || a.LogComplete {
		t.Fatalf("cursors = %d/%d complete=%v, want the acknowledged offset 100", a.RawInputOffset, a.PublicLogBytes, a.LogComplete)
	}
	wrong := f
	wrong.Epoch = 2
	stale(t, db.AcceptLog(ctx, LogAppend{Fence: wrong, RawOffset: 100, NewRawOffset: 120, NewPublicBytes: 110}))
	if err := db.AcceptLog(ctx, LogAppend{Fence: f, RawOffset: 100, NewRawOffset: 50}); err == nil || errors.Is(err, ErrStale) {
		t.Fatalf("backwards cursor: err = %v, want a validation error", err)
	}
	ok(t, db.AcceptLog(ctx, LogAppend{Fence: f, RawOffset: 100, NewRawOffset: 120, NewPublicBytes: 110, Complete: true}))
	if a := getAttempt(t, db, "att1"); a.RawInputOffset != 120 || a.PublicLogBytes != 110 || !a.LogComplete {
		t.Fatalf("cursors = %+v", a)
	}
	ok(t, db.FinalizeAttempt(ctx, fin("att1", wire.AttemptPassed)))
	stale(t, db.AcceptLog(ctx, LogAppend{Fence: f, RawOffset: 120, NewRawOffset: 130, NewPublicBytes: 120}))

	// A hosted LogAfter stream commits with epoch 0 on its own provider.
	submit(t, db, runSpec("r2", job("h"))) // job a would hit att1's cache entry
	claim(t, db, legID("r2", "h"), "hosted-att")
	ok(t, db.AcceptLog(ctx, LogAppend{Fence: LeaseFence{AttemptID: "hosted-att", ProviderID: hosted},
		NewRawOffset: 4096, NewPublicBytes: 4000, Complete: true}))
}

func TestStore_WorkerHello_GreaterBootIDStartsNewSessionAndLosesOldLeases(t *testing.T) {
	db, _ := openTemp(t)
	w := hello(t, db, "boot-1")
	if w.SessionEpoch != 1 || w.BootID != "boot-1" || w.Caps.OS != "linux" || len(w.Caps.Tags) != 1 || !w.Load.Accepting || !w.LastSeenAt.Equal(t0) {
		t.Fatalf("first hello = %+v", w)
	}
	f := workerLease(t, db, "r1", "sent")
	ok(t, db.SendLease(testCtx(t), f, at(70), t0))
	submit(t, db, runSpec("r2", job("a")))
	c := claimIn(legID("r2", "a"), "unsent", worker)
	c.LeaseExpiresAt = at(60)
	_, err := db.ClaimLeg(testCtx(t), c)
	ok(t, err)

	w = hello(t, db, "boot-2")
	if w.SessionEpoch != 2 || w.BootID != "boot-2" {
		t.Fatalf("second hello = %+v, want epoch 2", w)
	}
	if a := getAttempt(t, db, "sent"); a.State != wire.AttemptLost || a.ErrClass != wire.ErrClassTransient {
		t.Fatalf("lease of the previous session = %s/%q, want lost with class transient (R6-1)", a.State, a.ErrClass)
	}
	if l := getLeg(t, db, legID("r1", "a")); l.State != wire.LegQueued || l.ExcludedProvider != worker {
		t.Fatalf("leg of the lost lease = %+v, want requeued", l)
	}
	if a := getAttempt(t, db, "unsent"); !a.Live() || a.SessionEpoch != 0 {
		t.Fatalf("never-sent lease = %+v, want still live for the new session", a)
	}
}

func TestStore_WorkerHello_EqualBootIDReturnsSessionUnchanged(t *testing.T) {
	db, _ := openTemp(t)
	first := hello(t, db, "boot-1")
	workerLease(t, db, "r1", "att1")
	before := snapshot(t, db)
	again, err := db.WorkerHello(testCtx(t), Hello{ProviderID: worker, BootID: "boot-1", Now: at(30)})
	ok(t, err)
	if again.SessionEpoch != first.SessionEpoch || !again.LastSeenAt.Equal(first.LastSeenAt) {
		t.Fatalf("repeated hello = %+v, want %+v", again, first)
	}
	if after := snapshot(t, db); after != before {
		t.Fatal("a repeated hello changed the database")
	}
}

func TestStore_WorkerHello_SmallerBootIDIsStale(t *testing.T) {
	db, _ := openTemp(t)
	hello(t, db, "boot-2")
	before := snapshot(t, db)
	_, err := db.WorkerHello(testCtx(t), Hello{ProviderID: worker, BootID: "boot-1", Now: at(30)})
	stale(t, err)
	if after := snapshot(t, db); after != before {
		t.Fatal("a delayed hello from a dead boot changed the database")
	}
	w, err := db.GetWorker(testCtx(t), worker)
	ok(t, err)
	if w.BootID != "boot-2" {
		t.Fatalf("409 body boot ID = %q", w.BootID)
	}
	if _, err := db.WorkerHello(testCtx(t), Hello{ProviderID: worker, Now: t0}); err == nil {
		t.Fatal("hello without a boot ID accepted")
	}
}

func TestStore_RecordWorkerSync_EpochGuard(t *testing.T) {
	db, _ := openTemp(t)
	hello(t, db, "boot-1")
	in := WorkerSync{ProviderID: worker, Epoch: 1, Version: "0.1.1",
		Caps: wire.WorkerCaps{OS: "linux", Arch: "arm64", Slots: 4},
		Load: wire.WorkerLoad{CPU: 0.9, MemFreeMB: 100, DiskFreeMB: 5, Accepting: false}, Now: at(40)}
	ok(t, db.RecordWorkerSync(testCtx(t), in))
	w, err := db.GetWorker(testCtx(t), worker)
	ok(t, err)
	if w.Version != "0.1.1" || w.Caps.Slots != 4 || w.Load.Accepting || w.Load.CPU != 0.9 || !w.LastSeenAt.Equal(at(40)) || len(w.Caps.Tags) != 0 {
		t.Fatalf("worker = %+v", w)
	}
	in.Epoch = 2
	stale(t, db.RecordWorkerSync(testCtx(t), in))
	in.ProviderID, in.Epoch = "unknown-worker", 1
	stale(t, db.RecordWorkerSync(testCtx(t), in))
	all, err := db.Workers(testCtx(t))
	ok(t, err)
	if len(all) != 1 {
		t.Fatalf("Workers = %+v", all)
	}
	if _, err := db.GetWorker(testCtx(t), "unknown-worker"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetWorker(unknown) = %v", err)
	}
}

func TestStore_ExtendLiveLeases_OnlyLeasedLiveAttempts(t *testing.T) {
	db, _ := openTemp(t)
	hello(t, db, "boot-1")
	workerLease(t, db, "r1", "live")
	workerLease(t, db, "r2", "done")
	ok(t, db.FinalizeAttempt(testCtx(t), fin("done", wire.AttemptPassed)))
	submit(t, db, runSpec("r3", job("h"))) // job a would hit the cache entry of "done"
	claim(t, db, legID("r3", "h"), "hosted-att")
	ok(t, db.ExtendLiveLeases(testCtx(t), at(500)))
	if a := getAttempt(t, db, "live"); !a.LeaseExpiresAt.Equal(at(500)) {
		t.Fatalf("live lease expiry = %v", a.LeaseExpiresAt)
	}
	if a := getAttempt(t, db, "done"); !a.LeaseExpiresAt.Equal(at(60)) {
		t.Fatalf("terminal lease moved to %v", a.LeaseExpiresAt)
	}
	if a := getAttempt(t, db, "hosted-att"); !a.LeaseExpiresAt.IsZero() {
		t.Fatalf("hosted attempt got a lease: %v", a.LeaseExpiresAt)
	}
}
