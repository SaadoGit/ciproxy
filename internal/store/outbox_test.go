package store

import (
	"testing"

	"github.com/SaadoGit/ciproxy/internal/wire"
)

func pending(t *testing.T, db *DB) map[string]CommitStatus {
	t.Helper()
	ps, err := db.PendingStatuses(testCtx(t))
	ok(t, err)
	out := map[string]CommitStatus{}
	for _, p := range ps {
		if p.Run.ID != p.Leg.RunID || CommitStatus(p.Leg.StatusReported) == p.Status {
			t.Fatalf("pending %+v", p)
		}
		out[p.Leg.ID] = p.Status
	}
	return out
}

func TestStore_PendingStatuses_ReportingRunsOnly(t *testing.T) {
	db, _ := openTemp(t)
	quiet := runSpec("quiet", job("a"))
	submit(t, db, quiet)
	loud := runSpec("loud", job("a"), job("b", "a"))
	loud.Flags.Report = true
	submit(t, db, loud)
	got := pending(t, db)
	if len(got) != 2 || got[legID("loud", "a")] != StatusPending || got[legID("loud", "b")] != StatusPending {
		t.Fatalf("pending %v", got) // queued and blocked legs both report pending; the quiet run reports nothing
	}
}

func TestStore_MarkStatusReported_CASAndFollowsLegState(t *testing.T) {
	db, _ := openTemp(t)
	ctx := testCtx(t)
	in := runSpec("r1", job("a"), job("b", "a"))
	in.Flags.Report = true
	submit(t, db, in)
	a, b := legID("r1", "a"), legID("r1", "b")
	v0 := getRun(t, db, "r1").Run.Version
	ok(t, db.MarkStatusReported(ctx, a, "", StatusPending))
	ok(t, db.MarkStatusReported(ctx, b, "", StatusPending))
	if v := getRun(t, db, "r1").Run.Version; v <= v0 {
		t.Fatalf("version %d -> %d: a leg change bumps it", v0, v)
	}
	if got := pending(t, db); len(got) != 0 {
		t.Fatalf("pending after reporting %v", got)
	}
	snap := snapshot(t, db)
	stale(t, db.MarkStatusReported(ctx, a, "", StatusSuccess)) // a stale poster
	stale(t, db.MarkStatusReported(ctx, "missing", "", StatusSuccess))
	if snapshot(t, db) != snap {
		t.Fatal("a refused MarkStatusReported changed something")
	}

	claim(t, db, a, "att-1")
	dispatch(t, db, "att-1")
	f := fin("att-1", wire.AttemptFailed)
	ok(t, db.FinalizeAttempt(ctx, f)) // a failed, b skipped (dep_failed)
	got := pending(t, db)
	if len(got) != 2 || got[a] != StatusFailure || got[b] != StatusError {
		t.Fatalf("pending %v", got)
	}
	ok(t, db.MarkStatusReported(ctx, a, StatusPending, StatusFailure))
	if got := pending(t, db); len(got) != 1 || got[b] != StatusError {
		t.Fatalf("pending %v", got)
	}
}

func TestStore_StatusFor(t *testing.T) {
	for s, want := range map[wire.LegState]CommitStatus{
		wire.LegBlocked: StatusPending, wire.LegQueued: StatusPending, wire.LegAssigned: StatusPending,
		wire.LegRunning: StatusPending, wire.LegPassed: StatusSuccess, wire.LegFailed: StatusFailure,
		wire.LegErrored: StatusError, wire.LegCanceled: StatusError, wire.LegSkipped: StatusError,
	} {
		if got := StatusFor(s); got != want {
			t.Errorf("StatusFor(%s) = %s, want %s", s, got, want)
		}
	}
}
