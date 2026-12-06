package store

import (
	"errors"
	"testing"

	"github.com/SaadoGit/ciproxy/internal/wire"
)

// R6-2 coverage: one test per remote_refs transition and guard, RecordRemote,
// and the two reads. The outbox is in outbox_test.go.

func refState(t *testing.T, db *DB, runID string) RemoteRefState {
	t.Helper()
	r, err := db.RemoteRef(testCtx(t), runID)
	ok(t, err)
	return r.State
}

// pushedRef submits a one-leg run and walks its ref to pushed.
func pushedRef(t *testing.T, db *DB, id string) {
	t.Helper()
	in := runSpec(id, job("a"))
	in.Ready.Legs[0].InputHash = "hash-" + id // no cache hit from another run
	submit(t, db, in)
	ctx := testCtx(t)
	ok(t, db.InsertRefIntent(ctx, id, "refs/heads/_ciproxy/"+id, in.CommitSHA, t0))
	ok(t, db.MarkRefPushed(ctx, id))
}

func TestStore_RecordRemote_ActiveRunOnly(t *testing.T) {
	db, _ := openTemp(t)
	ctx := testCtx(t)
	submit(t, db, runSpec("r1", job("a")))
	before := getRun(t, db, "r1").Run
	if f := RemoteFactsOf(before); f != (RemoteFacts{}) {
		t.Fatalf("new run facts %+v, want unchecked", f)
	}
	want := RemoteFacts{Reachable: true, Tip: "feature", PushBlock: "no_opt_in"}
	ok(t, db.RecordRemote(ctx, "r1", want))
	after := getRun(t, db, "r1").Run
	if got := RemoteFactsOf(after); got != want {
		t.Fatalf("facts %+v, want %+v", got, want)
	}
	if after.Version <= before.Version {
		t.Fatalf("version %d -> %d: RecordRemote changes the run", before.Version, after.Version)
	}
	ok(t, db.RequestCancel(ctx, "r1", wire.CancelUser, at(1)))
	snap := snapshot(t, db)
	stale(t, db.RecordRemote(ctx, "r1", RemoteFacts{Owned: "_ciproxy/r1"}))
	stale(t, db.RecordRemote(ctx, "missing", want))
	if snapshot(t, db) != snap {
		t.Fatal("a refused RecordRemote changed something")
	}
}

func TestStore_InsertRefIntent_OncePerActiveRun(t *testing.T) {
	db, _ := openTemp(t)
	ctx := testCtx(t)
	submit(t, db, runSpec("r1", job("a")))
	ok(t, db.InsertRefIntent(ctx, "r1", "refs/heads/_ciproxy/r1", "c0ffee-r1", at(3)))
	r, err := db.RemoteRef(ctx, "r1")
	ok(t, err)
	if r.State != RefIntent || r.Ref != "refs/heads/_ciproxy/r1" || r.SHA != "c0ffee-r1" || !r.CreatedAt.Equal(at(3)) || !r.DeletedAt.IsZero() {
		t.Fatalf("row %+v", r)
	}
	stale(t, db.InsertRefIntent(ctx, "r1", "refs/heads/_ciproxy/r1", "c0ffee-r1", at(4))) // guard: no row

	submit(t, db, runSpec("r2", job("a")))
	ok(t, db.RequestCancel(ctx, "r2", wire.CancelUser, at(1)))
	stale(t, db.InsertRefIntent(ctx, "r2", "refs/heads/_ciproxy/r2", "c0ffee-r2", at(4))) // guard: run active
	stale(t, db.InsertRefIntent(ctx, "missing", "refs/heads/_ciproxy/x", "c0ffee", at(4)))
	if _, err := db.RemoteRef(ctx, "r2"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("RemoteRef(r2) = %v, want ErrNotFound", err)
	}
}

func TestStore_MarkRefPushed_FromIntentOnly(t *testing.T) {
	db, _ := openTemp(t)
	ctx := testCtx(t)
	stale(t, db.MarkRefPushed(ctx, "missing"))
	pushedRef(t, db, "r1")
	if s := refState(t, db, "r1"); s != RefPushed {
		t.Fatalf("state %s, want pushed", s)
	}
	stale(t, db.MarkRefPushed(ctx, "r1"))
}

func TestStore_MarkRefMoved_FromIntentPushedOrDeleting(t *testing.T) {
	db, _ := openTemp(t)
	ctx := testCtx(t)
	submit(t, db, runSpec("intent", job("a")))
	ok(t, db.InsertRefIntent(ctx, "intent", "refs/heads/_ciproxy/intent", "c0ffee-intent", t0))
	pushedRef(t, db, "pushed")
	pushedRef(t, db, "deleting")
	passLeg(t, db, legID("deleting", "a"), "att-deleting", at(10))
	ok(t, db.BeginRefDelete(ctx, "deleting", at(11)))
	for _, id := range []string{"intent", "pushed", "deleting"} {
		ok(t, db.MarkRefMoved(ctx, id))
		if s := refState(t, db, id); s != RefMoved {
			t.Fatalf("%s: state %s, want moved", id, s)
		}
		stale(t, db.MarkRefMoved(ctx, id)) // moved is final
	}
	pushedRef(t, db, "deleted")
	passLeg(t, db, legID("deleted", "a"), "att-deleted", at(10))
	ok(t, db.BeginRefDelete(ctx, "deleted", at(11)))
	ok(t, db.MarkRefDeleted(ctx, "deleted", at(12)))
	stale(t, db.MarkRefMoved(ctx, "deleted"))
	stale(t, db.MarkRefMoved(ctx, "missing"))
}

func TestStore_BeginRefDelete_RefusedWhileRunActive(t *testing.T) {
	db, _ := openTemp(t)
	ctx := testCtx(t)
	pushedRef(t, db, "r1") // two legs would be the same: the run stays active until all end
	snap := snapshot(t, db)
	stale(t, db.BeginRefDelete(ctx, "r1", at(1)))
	if snapshot(t, db) != snap {
		t.Fatal("a refused BeginRefDelete changed something")
	}
	passLeg(t, db, legID("r1", "a"), "att-1", at(10))
	ok(t, db.BeginRefDelete(ctx, "r1", at(11)))
	if s := refState(t, db, "r1"); s != RefDeleting {
		t.Fatalf("state %s, want deleting", s)
	}
	stale(t, db.BeginRefDelete(ctx, "r1", at(12))) // guard: pushed
}

func TestStore_BeginRefDelete_RefusedWhileAnAttemptIsLive(t *testing.T) {
	db, _ := openTemp(t)
	ctx := testCtx(t)
	pushedRef(t, db, "r1")
	claim(t, db, legID("r1", "a"), "att-1")
	dispatch(t, db, "att-1")
	ok(t, db.RequestCancel(ctx, "r1", wire.CancelUser, at(5))) // run terminal, vendor still running
	if d := getRun(t, db, "r1"); d.Run.State != wire.RunCanceled || !d.Attempts[0].Live() {
		t.Fatalf("run %s attempt %s", d.Run.State, d.Attempts[0].State)
	}
	stale(t, db.BeginRefDelete(ctx, "r1", at(6)))
	f := fin("att-1", wire.AttemptCanceled)
	ok(t, db.FinalizeAttempt(ctx, f))
	ok(t, db.BeginRefDelete(ctx, "r1", at(700)))
}

func TestStore_BeginRefDelete_RefusedWhileArtifactsPending(t *testing.T) {
	db, _ := openTemp(t)
	ctx := testCtx(t)
	pushedRef(t, db, "r1")
	claim(t, db, legID("r1", "a"), "att-1")
	dispatch(t, db, "att-1")
	f := fin("att-1", wire.AttemptPassed)
	f.ArtifactsState = wire.ArtifactsUnset // finalized with its output not yet collected
	ok(t, db.FinalizeAttempt(ctx, f))
	if d := getRun(t, db, "r1"); d.Run.State != wire.RunPassed {
		t.Fatalf("run %s, want passed", d.Run.State)
	}
	stale(t, db.BeginRefDelete(ctx, "r1", at(700)))

	// incomplete is final: the fetch gave up, nothing more will be collected.
	pushedRef(t, db, "r2")
	claim(t, db, legID("r2", "a"), "att-2")
	dispatch(t, db, "att-2")
	f = fin("att-2", wire.AttemptFailed)
	f.ArtifactsState = wire.ArtifactsIncomplete
	ok(t, db.FinalizeAttempt(ctx, f))
	ok(t, db.BeginRefDelete(ctx, "r2", at(700)))
}

// An attempt that never ran (lost, canceled before dispatch) has no output
// to collect: an unset artifacts_state does not hold the ref.
func TestStore_BeginRefDelete_AttemptsThatNeverRanDoNotHold(t *testing.T) {
	db, _ := openTemp(t)
	ctx := testCtx(t)
	pushedRef(t, db, "r1")
	claim(t, db, legID("r1", "a"), "att-1")
	ok(t, db.FinalizeAttempt(ctx, Finalize{AttemptID: "att-1", State: wire.AttemptLost, ErrClass: wire.ErrClassTransient, Now: at(60)}))
	claim(t, db, legID("r1", "a"), "att-2")
	ok(t, db.RequestCancel(ctx, "r1", wire.CancelUser, at(70)))
	ok(t, db.FinalizeAttempt(ctx, Finalize{AttemptID: "att-2", State: wire.AttemptCanceled, Now: at(71)}))
	ok(t, db.BeginRefDelete(ctx, "r1", at(72)))
}

func TestStore_MarkRefDeleted_FromDeletingOnly(t *testing.T) {
	db, _ := openTemp(t)
	ctx := testCtx(t)
	pushedRef(t, db, "r1")
	stale(t, db.MarkRefDeleted(ctx, "r1", at(1))) // pushed, not deleting
	passLeg(t, db, legID("r1", "a"), "att-1", at(10))
	ok(t, db.BeginRefDelete(ctx, "r1", at(11)))
	ok(t, db.MarkRefDeleted(ctx, "r1", at(12)))
	r, err := db.RemoteRef(ctx, "r1")
	ok(t, err)
	if r.State != RefDeleted || !r.DeletedAt.Equal(at(12)) {
		t.Fatalf("row %+v", r)
	}
	stale(t, db.MarkRefDeleted(ctx, "r1", at(13)))
}

func TestStore_RemoteRefsIn_ByState(t *testing.T) {
	db, _ := openTemp(t)
	ctx := testCtx(t)
	submit(t, db, runSpec("a-intent", job("a")))
	ok(t, db.InsertRefIntent(ctx, "a-intent", "refs/heads/_ciproxy/a-intent", "c0ffee-a-intent", t0))
	pushedRef(t, db, "b-pushed")
	pushedRef(t, db, "c-moved")
	ok(t, db.MarkRefMoved(ctx, "c-moved"))
	got, err := db.RemoteRefsIn(ctx, RefIntent, RefPushed, RefDeleting)
	ok(t, err)
	if len(got) != 2 || got[0].RunID != "a-intent" || got[1].RunID != "b-pushed" {
		t.Fatalf("rows %+v", got)
	}
	if got, err := db.RemoteRefsIn(ctx); err != nil || len(got) != 0 {
		t.Fatalf("no states: %v %v", got, err)
	}
}
