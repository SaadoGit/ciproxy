package store

// Coverage map for checkpoint C1: every transition of DESIGN §4.1 and every
// row and bullet of the §4.2 table, with the test that proves it.
//
// §4.1 transitions
//   SubmitRun ............ TestStore_SubmitRun_InsertsPending, TestStore_SubmitRun_ReadyGoesThroughMarkSourceReady,
//                          TestStore_SubmitRun_StoresTextsAndClient (R6-3),
//                          TestStore_SubmissionIDReplayReturnsOriginal (replay untouched, supersedes nothing)
//   MarkSourceReady ...... TestStore_MarkSourceReady_InsertsLegsAndAdvances, TestStore_MarkSourceReady_RequiresPending,
//                          TestStore_MarkSourceReady_SupersedesOlderByIDOrder,
//                          TestStore_MarkSourceReady_ArrivingRunCanceledWhenNewerActive (newer run ready),
//                          TestStore_MarkSourceReady_PendingNewerRunCancelsNothing (newer fails / becomes ready),
//                          TestStore_MarkSourceReady_NoSupersedeWhenNotApplicable
//   Advance(run) ......... TestStore_Advance_* (below, §4.2 rows 1–4), TestStore_Advance_PublicBumpsVersionOnly
//   ClaimLeg ............. TestStore_ClaimIsExclusive, TestStore_ClaimLeg_RequiresQueuedLegAndActiveRun,
//                          TestStore_ClaimLeg_CapacityGuard, TestStore_ClaimLeg_QuotaAdmission (ledger_test.go)
//   MarkDispatched ....... TestStore_MarkDispatched_PersistsHandle
//   SendLease ............ TestStore_SendLease_BindsEpoch, TestStore_SendLease_RefusesExpiredLease,
//                          TestStore_SendLease_RefusesOtherEpochOrProvider, TestStore_SendLease_RefusesAckedLease,
//                          TestStore_SendLease_RefusesCanceledAttempt (worker_test.go)
//   RenewLease ........... TestStore_RenewLease_AcksAndMovesExpiry (worker_test.go)
//   AcceptLog ............ TestStore_AcceptLog_OffsetGuard (worker_test.go)
//   RequestCancel ........ TestStore_RequestCancel_CancelsEveryNonTerminalLeg, TestStore_RequestCancel_PendingRun
//   FinalizeAttempt ...... TestStore_FinalizeAttempt_LegOutcomes, TestStore_FinalizeIsIdempotent,
//                          TestStore_FinalizeRacesCancel_BillsOnceNoCache, TestStore_FinalizeAttempt_CacheConditions,
//                          TestLedger_*, TestStore_FinalizeAttempt_UnknownCommitsReservationAsEstimate (ledger_test.go)
//   ExpireLease .......... TestStore_ExpireLease_ArmedValueGuard, TestStore_ExpireLease_RenewalFirstMakesItStale (worker_test.go)
//   every guard .......... TestStore_StaleGuardChangesNothing; version++ TestStore_VersionBumpsOnEveryChange
//
// Transitions beyond §4.1 (api.go): MarkStarted TestStore_MarkStarted_LegRunning; RequestAttemptCancel
// TestStore_RequestAttemptCancel_TimeoutBackstop; RecordStaleResult TestStore_RecordStaleResult_{AfterRetryPassed,BeforeRetryPassed,LegEndedByLostAttempt};
// ExpireQueuedLeg TestStore_ExpireQueuedLeg_ArmedValue; FailSource TestStore_FailSource_ErrorsPendingRun;
// WorkerHello TestStore_WorkerHello_{Greater,Equal,Smaller}BootID*; RecordWorkerSync TestStore_RecordWorkerSync_EpochGuard;
// ExtendLiveLeases TestStore_ExtendLiveLeases_OnlyLeasedLiveAttempts (worker_test.go); provider health and
// janitor in health_test.go (DeleteExpiredRuns_{RespectsRemoteRefs,WaitsForLiveAttempts,RemovesItsCacheEntries}); migration TestStore_Migrate_* (migrate_test.go).
//
// §4.2 table rows
//   created → blocked (unfinished after) ......... TestStore_MarkSourceReady_InsertsLegsAndAdvances
//   created/blocked → passed (cached) ............ TestStore_Advance_CacheHitPassesRunnableLeg, TestStore_Advance_CachedChildNeverBeforeParents
//   created/blocked → queued, runnable_at = now .. TestStore_MarkSourceReady_InsertsLegsAndAdvances, TestStore_Advance_CacheMissWhenEntryExpired,
//                                                  TestStore_Advance_NoCacheSkipsLookup, TestStore_Advance_UncacheableSkipsLookup
//   blocked → skipped (dep_failed, whole DAG) .... TestStore_Advance_SkipsThroughWholeDAG, TestStore_Advance_SkipsWhenAnyDepEndedOtherwise
//   queued → assigned (ClaimLeg) ................. TestStore_ClaimIsExclusive
//   queued → errored (no_provider) ............... TestStore_ExpireQueuedLeg_ArmedValue
//   assigned → running ........................... TestStore_MarkStarted_LegRunning
//   assigned/running, attempt passed ............. LegOutcomes "passed*"
//   assigned/running, attempt failed ............. LegOutcomes "failed*"
//   infra_error/lost, seq 1, retry: infra ........ LegOutcomes "infra_error seq1*", "lost seq1*"
//   same with seq 2, or retry: never ............. LegOutcomes "*seq2*", "*retry never*"
//   attempt unknown .............................. LegOutcomes "unknown*"
//   vendor canceled without a hub request ........ LegOutcomes "unsolicited cancel*"
//   any non-terminal → canceled (user/superseded)  TestStore_RequestCancel_CancelsEveryNonTerminalLeg, TestStore_MarkSourceReady_SupersedesOlderByIDOrder
// §4.2 bullets
//   cached child never before its parents ........ TestStore_Advance_CachedChildNeverBeforeParents
//   at most two attempts per leg ................. TestStore_OneLiveAttemptPerLeg
//   run state once every leg is terminal ......... TestStore_Advance_RunStateDerivation, TestStore_RequestCancel_CancelsEveryNonTerminalLeg
//   canceled leg stays canceled, late attempt .... TestStore_FinalizeRacesCancel_BillsOnceNoCache
//   stale result rejected by the fence ........... TestStore_RecordStaleResult_AfterRetryPassed, _BeforeRetryPassed,
//                                                  _LegEndedByLostAttempt (err_msg only; outcome_unknown comes from finalize)

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/SaadoGit/ciproxy/internal/manifest"
	"github.com/SaadoGit/ciproxy/internal/wire"
)

// ---- SubmitRun ----------------------------------------------------------

func TestStore_SubmitRun_InsertsPending(t *testing.T) {
	db, _ := openTemp(t)
	in := runSpec("r1")
	in.Flags = wire.RunFlags{NoCache: true, Provider: hosted}
	run := submit(t, db, in)
	if run.SourceState != wire.SourcePending || run.State != wire.RunActive || run.Version != 1 {
		t.Fatalf("run = %+v, want pending, active, version 1", run)
	}
	if run.Flags != in.Flags || !run.CreatedAt.Equal(t0) || !run.FinishedAt.IsZero() {
		t.Fatalf("flags %+v created %v finished %v", run.Flags, run.CreatedAt, run.FinishedAt)
	}
	if d := getRun(t, db, "r1"); len(d.Legs) != 0 {
		t.Fatalf("pending run has %d legs, want none before readiness", len(d.Legs))
	}
	pending, err := db.PendingRuns(testCtx(t))
	ok(t, err)
	if len(pending) != 1 || pending[0].ID != "r1" {
		t.Fatalf("PendingRuns = %+v", pending)
	}
}

func TestStore_SubmitRun_ReadyGoesThroughMarkSourceReady(t *testing.T) {
	db, _ := openTemp(t)
	run := submit(t, db, runSpec("r1", job("a")))
	if run.SourceState != wire.SourceReady || run.TreeSHA != "tree-r1" {
		t.Fatalf("run = %+v, want ready with tree", run)
	}
	if l := getLeg(t, db, legID("r1", "a")); l.State != wire.LegQueued || !l.RunnableAt.Equal(t0) {
		t.Fatalf("leg = %+v, want queued at t0", l)
	}
}

func TestStore_SubmissionIDReplayReturnsOriginal(t *testing.T) {
	db, _ := openTemp(t)
	older := submit(t, db, runSpec("r01", job("a"))) // same key: a supersede target
	orig := submit(t, db, runSpec("r02"))            // pending
	before := snapshot(t, db)

	replay := runSpec("r03", job("a"))
	replay.SubmissionID = orig.SubmissionID
	replay.Ready.Supersede = true
	got, created, err := db.SubmitRun(testCtx(t), replay)
	ok(t, err)
	if created || got.ID != "r02" || got.SourceState != wire.SourcePending || got.Version != orig.Version {
		t.Fatalf("replay = %+v created=%v, want the original pending run untouched", got, created)
	}
	if after := snapshot(t, db); after != before {
		t.Fatalf("replay changed the database:\nbefore %s\nafter %s", before, after)
	}
	if r := getRun(t, db, older.ID).Run; r.State != wire.RunActive {
		t.Fatalf("older run %s after a replay, want still active", r.State)
	}
}

func TestStore_SubmitRun_StoresTextsAndClient(t *testing.T) {
	db, _ := openTemp(t)
	in := runSpec("r1", job("a"))
	in.Title, in.Description, in.Client = "fix the login flake", "agent session 4\nretry after rebase", "laptop"
	run := submit(t, db, in)
	got := getRun(t, db, "r1").Run
	for _, r := range []Run{run, got} {
		if r.Title != in.Title || r.Description != in.Description || r.Client != in.Client {
			t.Fatalf("run = %+v, want the submitted title, description and client", r)
		}
	}
	listed, err := db.ListRuns(testCtx(t), 10)
	ok(t, err)
	if len(listed) != 1 || listed[0].Title != in.Title || listed[0].Client != in.Client {
		t.Fatalf("ListRuns = %+v", listed)
	}

	// A replay with other texts keeps the first submission's.
	replay := runSpec("r2", job("a"))
	replay.SubmissionID = in.SubmissionID
	replay.Title, replay.Description, replay.Client = "other", "other", "phone"
	again, created, err := db.SubmitRun(testCtx(t), replay)
	ok(t, err)
	if created || again.ID != "r1" || again.Title != in.Title || again.Description != in.Description || again.Client != in.Client {
		t.Fatalf("replay = %+v created=%v, want r1 with its first texts", again, created)
	}
}

// ---- MarkSourceReady and supersede --------------------------------------

func TestStore_MarkSourceReady_InsertsLegsAndAdvances(t *testing.T) {
	db, _ := openTemp(t)
	submit(t, db, runSpec("r1"))
	ok(t, db.MarkSourceReady(testCtx(t), "r1", *ready("r1", at(5), job("a"), job("b", "a"), job("c"))))

	d := getRun(t, db, "r1")
	if d.Run.SourceState != wire.SourceReady || d.Run.TreeSHA != "tree-r1" || d.Run.Version != 2 {
		t.Fatalf("run = %+v", d.Run)
	}
	want := map[string]wire.LegState{"a": wire.LegQueued, "b": wire.LegBlocked, "c": wire.LegQueued}
	for _, l := range d.Legs {
		if l.State != want[l.Job] {
			t.Errorf("leg %s = %s, want %s", l.Job, l.State, want[l.Job])
		}
		if l.State == wire.LegQueued && !l.RunnableAt.Equal(at(5)) {
			t.Errorf("leg %s runnable_at = %v, want now", l.Job, l.RunnableAt)
		}
		if l.JobSpec.Name != l.Job || l.InputHash != "hash-"+l.Job {
			t.Errorf("leg %s job_json/hash not round-tripped: %+v", l.Job, l)
		}
	}
	if b := getLeg(t, db, legID("r1", "b")); len(b.After) != 1 || b.After[0] != "a" || !b.RunnableAt.IsZero() {
		t.Fatalf("blocked leg = %+v", b)
	}
}

func TestStore_MarkSourceReady_RequiresPending(t *testing.T) {
	db, _ := openTemp(t)
	submit(t, db, runSpec("r1", job("a")))
	stale(t, db.MarkSourceReady(testCtx(t), "r1", *ready("r1", t0, job("a"))))

	submit(t, db, runSpec("r2"))
	ok(t, db.RequestCancel(testCtx(t), "r2", wire.CancelUser, t0))
	stale(t, db.MarkSourceReady(testCtx(t), "r2", *ready("r2", t0, job("a"))))

	submit(t, db, runSpec("r3"))
	if err := db.MarkSourceReady(testCtx(t), "r3", *ready("r3", t0, job("b", "missing"))); err == nil || errors.Is(err, ErrStale) {
		t.Fatalf("leg after an unknown job: err = %v, want a validation error", err)
	}
	if r := getRun(t, db, "r3").Run; r.SourceState != wire.SourcePending {
		t.Fatalf("failed validation left the run %s", r.SourceState)
	}
}

func TestStore_MarkSourceReady_SupersedesOlderByIDOrder(t *testing.T) {
	db, _ := openTemp(t)
	submit(t, db, runSpec("r01", job("a"), job("b", "a")))
	claim(t, db, legID("r01", "a"), "att1")
	submit(t, db, runSpec("r02")) // pending: still active, also older
	other := runSpec("r00", job("a"))
	other.Branch = "other" // a different key
	submit(t, db, other)

	arriving := runSpec("r03", job("a"))
	arriving.Ready.Supersede = true
	arriving.Ready.Now = at(9)
	submit(t, db, arriving)

	for _, id := range []string{"r01", "r02"} {
		r := getRun(t, db, id).Run
		if r.State != wire.RunCanceled || r.CancelReason != wire.CancelSuperseded || r.SupersededBy != "r03" || !r.FinishedAt.Equal(at(9)) {
			t.Fatalf("run %s = %+v, want canceled superseded by r03", id, r)
		}
	}
	for _, l := range getRun(t, db, "r01").Legs {
		if l.State != wire.LegCanceled || l.Reason != wire.ReasonSuperseded || l.AttemptID != "" {
			t.Fatalf("leg %s = %+v, want canceled superseded", l.Job, l)
		}
	}
	if a := getAttempt(t, db, "att1"); !a.Live() || !a.CancelRequestedAt.Equal(at(9)) {
		t.Fatalf("live attempt of the superseded run = %+v, want cancel requested and still live", a)
	}
	if r := getRun(t, db, "r00").Run; r.State != wire.RunActive {
		t.Fatalf("run on another branch %s, want active", r.State)
	}
	if r := getRun(t, db, "r03").Run; r.State != wire.RunActive {
		t.Fatalf("arriving run %s, want active", r.State)
	}
}

func TestStore_MarkSourceReady_ArrivingRunCanceledWhenNewerActive(t *testing.T) {
	db, _ := openTemp(t)
	submit(t, db, runSpec("r01"))
	submit(t, db, runSpec("r02", job("a"))) // newer and ready; it did not supersede (Supersede false)
	in := *ready("r01", at(3), job("a"), job("b", "a"))
	in.Supersede = true
	ok(t, db.MarkSourceReady(testCtx(t), "r01", in))

	d := getRun(t, db, "r01")
	if d.Run.State != wire.RunCanceled || d.Run.CancelReason != wire.CancelSuperseded || d.Run.SupersededBy != "r02" {
		t.Fatalf("arriving run = %+v, want canceled superseded by r02", d.Run)
	}
	if len(d.Legs) != 2 {
		t.Fatalf("legs = %d, want both inserted", len(d.Legs))
	}
	for _, l := range d.Legs {
		if l.State != wire.LegCanceled || l.Reason != wire.ReasonSuperseded {
			t.Fatalf("leg %s = %s/%s, want canceled superseded", l.Job, l.State, l.Reason)
		}
	}
	if r := getRun(t, db, "r02").Run; r.State != wire.RunActive {
		t.Fatalf("newer run %s, want untouched", r.State)
	}
}

func TestStore_MarkSourceReady_PendingNewerRunCancelsNothing(t *testing.T) {
	setup := func(t *testing.T) *DB {
		db, _ := openTemp(t)
		submit(t, db, runSpec("r01"))
		submit(t, db, runSpec("r02")) // newer, still uploading
		in := *ready("r01", at(3), job("a"))
		in.Supersede = true
		ok(t, db.MarkSourceReady(testCtx(t), "r01", in))
		if r := getRun(t, db, "r01").Run; r.State != wire.RunActive {
			t.Fatalf("r01 = %+v, want active: a pending newer run may still fail its upload", r)
		}
		return db
	}
	t.Run("newer upload fails", func(t *testing.T) {
		db := setup(t)
		ok(t, db.FailSource(testCtx(t), "r02", wire.RunErrorSourceTimeout, "", at(600)))
		if r := getRun(t, db, "r01").Run; r.State != wire.RunActive || r.CancelReason != wire.CancelNone {
			t.Fatalf("r01 = %+v after r02 failed, want unaffected", r)
		}
	})
	t.Run("newer becomes ready", func(t *testing.T) {
		db := setup(t)
		in := *ready("r02", at(9), job("a"))
		in.Supersede = true
		ok(t, db.MarkSourceReady(testCtx(t), "r02", in))
		r := getRun(t, db, "r01").Run
		if r.State != wire.RunCanceled || r.CancelReason != wire.CancelSuperseded || r.SupersededBy != "r02" {
			t.Fatalf("r01 = %+v, want canceled superseded by r02", r)
		}
		if r := getRun(t, db, "r02").Run; r.State != wire.RunActive {
			t.Fatalf("r02 = %s, want active", r.State)
		}
	})
}

func TestStore_MarkSourceReady_NoSupersedeWhenNotApplicable(t *testing.T) {
	db, _ := openTemp(t)
	submit(t, db, runSpec("r01", job("a")))
	submit(t, db, runSpec("r02", job("a"))) // Supersede false: --no-supersede or an ignored branch
	detachedOld := runSpec("r03", job("a"))
	detachedOld.Branch = ""
	submit(t, db, detachedOld)
	detached := runSpec("r04", job("a"))
	detached.Branch = ""
	detached.Ready.Supersede = true // ignored for detached HEAD
	submit(t, db, detached)
	for _, id := range []string{"r01", "r02", "r03", "r04"} {
		if r := getRun(t, db, id).Run; r.State != wire.RunActive {
			t.Fatalf("run %s = %s, want active", id, r.State)
		}
	}
}

// ---- Advance ------------------------------------------------------------

// passLeg runs one claimed attempt to a passed finalize.
func passLeg(t *testing.T, db *DB, leg, attempt string, now time.Time) {
	t.Helper()
	claim(t, db, leg, attempt)
	dispatch(t, db, attempt)
	f := fin(attempt, wire.AttemptPassed)
	f.Now = now
	ok(t, db.FinalizeAttempt(testCtx(t), f))
}

func seedCache(t *testing.T, db *DB, j manifest.Job, expires time.Time) string {
	t.Helper()
	src := "seed-" + j.Name
	submit(t, db, runSpec(src, job(j.Name)))
	passLeg(t, db, legID(src, j.Name), "att-"+src, t0)
	_, err := db.write.ExecContext(testCtx(t), `UPDATE cache_entries SET expires_at = ? WHERE attempt_id = ?`, expires.Unix(), "att-"+src)
	ok(t, err)
	return "att-" + src
}

func TestStore_Advance_CacheHitPassesRunnableLeg(t *testing.T) {
	db, _ := openTemp(t)
	cached := seedCache(t, db, job("a"), at(1000))
	submit(t, db, runSpec("r1", job("a")))
	l := getLeg(t, db, legID("r1", "a"))
	if l.State != wire.LegPassed || l.Reason != wire.ReasonCached || l.ResultAttemptID != cached || l.ExitCode == nil || *l.ExitCode != 0 {
		t.Fatalf("leg = %+v, want passed (cached) serving %s", l, cached)
	}
	if r := getRun(t, db, "r1").Run; r.State != wire.RunPassed {
		t.Fatalf("run = %s, want passed", r.State)
	}
}

func TestStore_Advance_CachedChildNeverBeforeParents(t *testing.T) {
	db, _ := openTemp(t)
	cached := seedCache(t, db, job("b"), at(10_000))
	submit(t, db, runSpec("r1", job("a"), job("b", "a")))
	if b := getLeg(t, db, legID("r1", "b")); b.State != wire.LegBlocked {
		t.Fatalf("child with a cache hit = %s before its parent passed, want blocked", b.State)
	}
	passLeg(t, db, legID("r1", "a"), "att-a", at(700))
	b := getLeg(t, db, legID("r1", "b"))
	if b.State != wire.LegPassed || b.Reason != wire.ReasonCached || b.ResultAttemptID != cached || !b.FinishedAt.Equal(at(700)) {
		t.Fatalf("child = %+v, want cached once the parent passed", b)
	}
	if r := getRun(t, db, "r1").Run; r.State != wire.RunPassed {
		t.Fatalf("run = %s", r.State)
	}
}

func TestStore_Advance_CacheMissWhenEntryExpired(t *testing.T) {
	db, _ := openTemp(t)
	seedCache(t, db, job("a"), t0) // expires_at == now: not live
	submit(t, db, runSpec("r1", job("a")))
	if l := getLeg(t, db, legID("r1", "a")); l.State != wire.LegQueued {
		t.Fatalf("leg = %s, want queued on an expired entry", l.State)
	}
	hit, found, err := db.LookupCache(testCtx(t), "example-app", "a", "hash-a", t0)
	ok(t, err)
	if found {
		t.Fatalf("LookupCache returned expired entry %+v", hit)
	}
	_, found, err = db.LookupCache(testCtx(t), "example-app", "a", "hash-a", t0.Add(-time.Second))
	ok(t, err)
	if !found {
		t.Fatal("LookupCache missed an entry that is still live")
	}
}

func TestStore_Advance_NoCacheSkipsLookup(t *testing.T) {
	db, _ := openTemp(t)
	seedCache(t, db, job("a"), at(10_000))
	in := runSpec("r1", job("a"))
	in.Flags.NoCache = true
	submit(t, db, in)
	if l := getLeg(t, db, legID("r1", "a")); l.State != wire.LegQueued {
		t.Fatalf("leg = %s, want queued with --no-cache", l.State)
	}
	passLeg(t, db, legID("r1", "a"), "att-r1", at(800))
	c := cacheEntries(t, db)
	if len(c) != 1 || c[0].AttemptID != "att-r1" {
		t.Fatalf("cache = %+v, want --no-cache to still write its result", c)
	}
}

func TestStore_Advance_UncacheableSkipsLookup(t *testing.T) {
	db, _ := openTemp(t)
	seedCache(t, db, job("a"), at(10_000))
	submit(t, db, runSpec("r1", neverRetry(job("a"))))
	if l := getLeg(t, db, legID("r1", "a")); l.State != wire.LegQueued || l.Cacheable {
		t.Fatalf("leg = %+v, want queued and uncacheable", l)
	}
}

func TestStore_Advance_SkipsThroughWholeDAG(t *testing.T) {
	db, _ := openTemp(t)
	submit(t, db, runSpec("r1", job("a"), job("b", "a"), job("c", "b"), job("d", "a", "e"), job("e")))
	claim(t, db, legID("r1", "a"), "att-a")
	ok(t, db.FinalizeAttempt(testCtx(t), fin("att-a", wire.AttemptFailed)))
	for _, j := range []string{"b", "c", "d"} {
		if l := getLeg(t, db, legID("r1", j)); l.State != wire.LegSkipped || l.Reason != wire.ReasonDepFailed || !l.FinishedAt.Equal(at(600)) {
			t.Fatalf("leg %s = %+v, want skipped (dep_failed)", j, l)
		}
	}
	if r := getRun(t, db, "r1").Run; r.State != wire.RunActive {
		t.Fatalf("run = %s while e is still queued, want active", r.State)
	}
	passLeg(t, db, legID("r1", "e"), "att-e", at(900))
	r := getRun(t, db, "r1").Run
	if r.State != wire.RunFailed || !r.FinishedAt.Equal(at(900)) {
		t.Fatalf("run = %+v, want failed", r)
	}
}

func TestStore_Advance_SkipsWhenAnyDepEndedOtherwise(t *testing.T) {
	db, _ := openTemp(t)
	submit(t, db, runSpec("r1", job("a"), job("b"), job("c", "a", "b")))
	claim(t, db, legID("r1", "a"), "att-a")
	f := fin("att-a", wire.AttemptUnknown)
	ok(t, db.FinalizeAttempt(testCtx(t), f))
	if c := getLeg(t, db, legID("r1", "c")); c.State != wire.LegSkipped {
		t.Fatalf("c = %s while b is still queued, want skipped at once", c.State)
	}
}

func TestStore_Advance_RunStateDerivation(t *testing.T) {
	cases := []struct {
		name     string
		outcomes []wire.AttemptState
		want     wire.RunState
	}{
		{"all passed", []wire.AttemptState{wire.AttemptPassed, wire.AttemptPassed}, wire.RunPassed},
		{"failed beats errored", []wire.AttemptState{wire.AttemptUnknown, wire.AttemptFailed}, wire.RunFailed},
		{"errored beats passed", []wire.AttemptState{wire.AttemptPassed, wire.AttemptUnknown}, wire.RunErrored},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db, _ := openTemp(t)
			submit(t, db, runSpec("r1", job("a"), job("b")))
			for i, j := range []string{"a", "b"} {
				att := "att-" + j
				claim(t, db, legID("r1", j), att)
				ok(t, db.FinalizeAttempt(testCtx(t), fin(att, tc.outcomes[i])))
				if r := getRun(t, db, "r1").Run; i == 0 && r.State != wire.RunActive {
					t.Fatalf("run = %s with a leg still queued, want active", r.State)
				}
			}
			if r := getRun(t, db, "r1").Run; r.State != tc.want {
				t.Fatalf("run = %s, want %s", r.State, tc.want)
			}
		})
	}
}

func TestStore_Advance_PublicBumpsVersionOnly(t *testing.T) {
	db, _ := openTemp(t)
	submit(t, db, runSpec("r1", job("a"), job("b", "a")))
	before := getRun(t, db, "r1")
	ok(t, db.Advance(testCtx(t), "r1", at(50)))
	after := getRun(t, db, "r1")
	if after.Run.Version != before.Run.Version+1 {
		t.Fatalf("version %d -> %d, want +1", before.Run.Version, after.Run.Version)
	}
	for i := range after.Legs {
		if after.Legs[i].State != before.Legs[i].State || !after.Legs[i].RunnableAt.Equal(before.Legs[i].RunnableAt) {
			t.Fatalf("Advance at a fixpoint changed leg %s", after.Legs[i].Job)
		}
	}
	if err := db.Advance(testCtx(t), "missing", t0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Advance(missing) = %v, want ErrNotFound", err)
	}
}

// ---- ClaimLeg -----------------------------------------------------------

func TestStore_ClaimIsExclusive(t *testing.T) {
	db, _ := openTemp(t)
	submit(t, db, runSpec("r1", job("a")))
	const n = 32
	errs := make([]error, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, errs[i] = db.ClaimLeg(testCtx(t), claimIn(legID("r1", "a"), "att-"+string(rune('A'+i)), hosted))
		}()
	}
	close(start)
	wg.Wait()
	wins := 0
	for _, err := range errs {
		switch {
		case err == nil:
			wins++
		case !errors.Is(err, ErrStale):
			t.Fatalf("claim error %v, want nil or ErrStale", err)
		}
	}
	d := getRun(t, db, "r1")
	if wins != 1 || len(d.Attempts) != 1 {
		t.Fatalf("%d claims won, %d attempts; want exactly one", wins, len(d.Attempts))
	}
	l := d.Legs[0]
	if l.State != wire.LegAssigned || l.AttemptID != d.Attempts[0].ID || l.ResultAttemptID != d.Attempts[0].ID {
		t.Fatalf("leg = %+v", l)
	}
	if a := d.Attempts[0]; a.State != wire.AttemptDispatching || a.Seq != 1 || a.ProviderID != hosted || a.Platform != "linux/amd64" || !a.CreatedAt.Equal(t0) {
		t.Fatalf("attempt = %+v", a)
	}
}

func TestStore_ClaimLeg_RequiresQueuedLegAndActiveRun(t *testing.T) {
	db, _ := openTemp(t)
	submit(t, db, runSpec("r1", job("a"), job("b", "a")))
	_, err := db.ClaimLeg(testCtx(t), claimIn(legID("r1", "b"), "att-b", hosted))
	stale(t, err) // blocked
	submit(t, db, runSpec("r2", job("a")))
	ok(t, db.RequestCancel(testCtx(t), "r2", wire.CancelUser, t0))
	_, err = db.ClaimLeg(testCtx(t), claimIn(legID("r2", "a"), "att-r2", hosted))
	stale(t, err) // run canceled
	_, err = db.ClaimLeg(testCtx(t), claimIn("no-such-leg", "att-x", hosted))
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("claim of a missing leg = %v, want ErrNotFound", err)
	}
}

func TestStore_ClaimLeg_CapacityGuard(t *testing.T) {
	db, _ := openTemp(t)
	submit(t, db, runSpec("r1", job("a"), job("b"), job("c")))
	c := claimIn(legID("r1", "a"), "att-a", hosted)
	c.Capacity = 1
	_, err := db.ClaimLeg(testCtx(t), c)
	ok(t, err)
	c.LegID, c.AttemptID = legID("r1", "b"), "att-b"
	_, err = db.ClaimLeg(testCtx(t), c)
	stale(t, err)
	c.ProviderID = "cm" // another provider has room
	_, err = db.ClaimLeg(testCtx(t), c)
	ok(t, err)

	// A canceled attempt still running at the vendor keeps its slot (§4.3).
	ok(t, db.RequestCancel(testCtx(t), "r1", wire.CancelUser, t0))
	submit(t, db, runSpec("r2", job("a")))
	c = claimIn(legID("r2", "a"), "att-r2", hosted)
	c.Capacity = 1
	_, err = db.ClaimLeg(testCtx(t), c)
	stale(t, err)
	counts, err := db.LiveAttemptCounts(testCtx(t))
	ok(t, err)
	if counts[hosted] != 1 || counts["cm"] != 1 {
		t.Fatalf("LiveAttemptCounts = %v", counts)
	}
}

func TestStore_OneLiveAttemptPerLeg(t *testing.T) {
	db, _ := openTemp(t)
	submit(t, db, runSpec("r1", job("a")))
	l := legID("r1", "a")
	claim(t, db, l, "att1")
	_, err := db.ClaimLeg(testCtx(t), claimIn(l, "att2", hosted))
	stale(t, err)

	// The unique index holds even against a write that skips the guards.
	_, err = db.write.ExecContext(testCtx(t), `INSERT INTO attempts (id, leg_id, seq, provider_id, platform, state, created_at)
		VALUES ('rogue', ?, 9, 'cm', 'linux/amd64', 'running', 0)`, l)
	if err == nil {
		t.Fatal("a second live attempt for one leg was inserted")
	}

	// Retry: the first attempt fails infra, the second claim gets seq 2.
	ok(t, db.FinalizeAttempt(testCtx(t), fin("att1", wire.AttemptInfraError)))
	a2, err := db.ClaimLeg(testCtx(t), claimIn(l, "att2", "cm"))
	ok(t, err)
	if a2.Seq != 2 {
		t.Fatalf("second attempt seq = %d", a2.Seq)
	}
	ok(t, db.FinalizeAttempt(testCtx(t), fin("att2", wire.AttemptInfraError)))
	if got := getLeg(t, db, l); got.State != wire.LegErrored || got.Reason != wire.ReasonRetriesExhausted {
		t.Fatalf("leg after two infra errors = %s/%s", got.State, got.Reason)
	}
	// At most two attempts: even a leg forced back to queued gets no third.
	_, err = db.write.ExecContext(testCtx(t), `UPDATE legs SET state = 'queued' WHERE id = ?`, l)
	ok(t, err)
	_, err = db.ClaimLeg(testCtx(t), claimIn(l, "att3", hosted))
	stale(t, err)
}

// ---- MarkDispatched, MarkStarted, RequestAttemptCancel -------------------

func TestStore_MarkDispatched_PersistsHandle(t *testing.T) {
	db, _ := openTemp(t)
	submit(t, db, runSpec("r1", job("a")))
	claim(t, db, legID("r1", "a"), "att1")
	h := Dispatched{ExternalID: "12345", URL: "https://ci.example.com/run/12345", Data: []byte(`{"job_id":7}`)}
	ok(t, db.MarkDispatched(testCtx(t), "att1", h, t0))
	a := getAttempt(t, db, "att1")
	if a.State != wire.AttemptRunning || a.ExternalID != "12345" || a.ExternalURL != h.URL || string(a.HandleData) != `{"job_id":7}` {
		t.Fatalf("attempt = %+v", a)
	}
	stale(t, db.MarkDispatched(testCtx(t), "att1", h, t0))
}

func TestStore_MarkStarted_LegRunning(t *testing.T) {
	db, _ := openTemp(t)
	submit(t, db, runSpec("r1", job("a")))
	claim(t, db, legID("r1", "a"), "att1")
	stale(t, db.MarkStarted(testCtx(t), "att1", at(10), at(10))) // still dispatching
	dispatch(t, db, "att1")
	ok(t, db.MarkStarted(testCtx(t), "att1", at(10), at(11)))
	if l := getLeg(t, db, legID("r1", "a")); l.State != wire.LegRunning {
		t.Fatalf("leg = %s, want running", l.State)
	}
	if a := getAttempt(t, db, "att1"); !a.StartedAt.Equal(at(10)) {
		t.Fatalf("started_at = %v", a.StartedAt)
	}
	stale(t, db.MarkStarted(testCtx(t), "att1", at(20), at(20)))
	// Finalize keeps the first started_at.
	f := fin("att1", wire.AttemptPassed)
	f.StartedAt = at(30)
	ok(t, db.FinalizeAttempt(testCtx(t), f))
	if a := getAttempt(t, db, "att1"); !a.StartedAt.Equal(at(10)) {
		t.Fatalf("started_at after finalize = %v, want the first one", a.StartedAt)
	}
}

func TestStore_RequestAttemptCancel_TimeoutBackstop(t *testing.T) {
	db, _ := openTemp(t)
	submit(t, db, runSpec("r1", job("a")))
	claim(t, db, legID("r1", "a"), "att1")
	dispatch(t, db, "att1")
	ok(t, db.RequestAttemptCancel(testCtx(t), "att1", at(100)))
	stale(t, db.RequestAttemptCancel(testCtx(t), "att1", at(101)))
	if l := getLeg(t, db, legID("r1", "a")); l.State != wire.LegAssigned {
		t.Fatalf("leg = %s, want untouched by an attempt cancel", l.State)
	}
	if a := getAttempt(t, db, "att1"); !a.CancelRequestedAt.Equal(at(100)) {
		t.Fatalf("cancel_requested_at = %v", a.CancelRequestedAt)
	}
	ok(t, db.FinalizeAttempt(testCtx(t), fin("att1", wire.AttemptCanceled)))
	if l := getLeg(t, db, legID("r1", "a")); l.State != wire.LegFailed || l.Reason != wire.ReasonTimeout {
		t.Fatalf("leg = %s/%s, want failed (timeout)", l.State, l.Reason)
	}
	stale(t, db.RequestAttemptCancel(testCtx(t), "att1", at(700))) // no longer live
}

// ---- RequestCancel -------------------------------------------------------

func TestStore_RequestCancel_CancelsEveryNonTerminalLeg(t *testing.T) {
	db, _ := openTemp(t)
	submit(t, db, runSpec("r1", job("done"), job("bad"), job("blocked", "done", "queued"),
		job("queued"), job("assigned"), job("running")))
	passLeg(t, db, legID("r1", "done"), "att-done", at(10))
	claim(t, db, legID("r1", "bad"), "att-bad")
	ok(t, db.FinalizeAttempt(testCtx(t), fin("att-bad", wire.AttemptFailed)))
	claim(t, db, legID("r1", "assigned"), "att-assigned")
	claim(t, db, legID("r1", "running"), "att-running")
	dispatch(t, db, "att-running")
	ok(t, db.MarkStarted(testCtx(t), "att-running", at(20), at(20)))

	ok(t, db.RequestCancel(testCtx(t), "r1", wire.CancelUser, at(30)))
	d := getRun(t, db, "r1")
	if d.Run.State != wire.RunCanceled || d.Run.CancelReason != wire.CancelUser || !d.Run.FinishedAt.Equal(at(30)) {
		t.Fatalf("run = %+v, want canceled (user) even though a leg failed", d.Run)
	}
	want := map[string]wire.LegState{"done": wire.LegPassed, "bad": wire.LegFailed, "blocked": wire.LegCanceled,
		"queued": wire.LegCanceled, "assigned": wire.LegCanceled, "running": wire.LegCanceled}
	for _, l := range d.Legs {
		if l.State != want[l.Job] {
			t.Errorf("leg %s = %s, want %s", l.Job, l.State, want[l.Job])
		}
		if l.State == wire.LegCanceled && (l.Reason != wire.ReasonUser || l.AttemptID != "") {
			t.Errorf("canceled leg %s = %+v", l.Job, l)
		}
	}
	for _, id := range []string{"att-assigned", "att-running"} {
		if a := getAttempt(t, db, id); !a.Live() || !a.CancelRequestedAt.Equal(at(30)) {
			t.Errorf("attempt %s = %s cancel_requested_at %v, want live with cancel requested", id, a.State, a.CancelRequestedAt)
		}
	}
	stale(t, db.RequestCancel(testCtx(t), "r1", wire.CancelUser, at(31)))
}

func TestStore_RequestCancel_PendingRun(t *testing.T) {
	db, _ := openTemp(t)
	submit(t, db, runSpec("r1"))
	ok(t, db.RequestCancel(testCtx(t), "r1", wire.CancelUser, at(5)))
	if r := getRun(t, db, "r1").Run; r.State != wire.RunCanceled || r.SourceState != wire.SourcePending {
		t.Fatalf("run = %+v", r)
	}
	pending, err := db.PendingRuns(testCtx(t))
	ok(t, err)
	if len(pending) != 0 {
		t.Fatalf("PendingRuns lists a canceled run: %+v", pending)
	}
}

// ---- FinalizeAttempt -----------------------------------------------------

func TestStore_FinalizeAttempt_LegOutcomes(t *testing.T) {
	type tc struct {
		name            string
		retry           manifest.Retry
		second          bool // finalize the second attempt (the first ended infra_error)
		started         bool // leg running rather than assigned
		cancelRequested bool
		state           wire.AttemptState
		leg             wire.LegState
		reason          wire.LegReason
		run             wire.RunState
		cache           bool
	}
	cases := []tc{
		{name: "passed from assigned", state: wire.AttemptPassed, leg: wire.LegPassed, run: wire.RunPassed, cache: true},
		{name: "passed from running", started: true, state: wire.AttemptPassed, leg: wire.LegPassed, run: wire.RunPassed, cache: true},
		{name: "failed from running, never retried", started: true, state: wire.AttemptFailed, leg: wire.LegFailed, run: wire.RunFailed},
		{name: "failed from assigned", state: wire.AttemptFailed, leg: wire.LegFailed, run: wire.RunFailed},
		{name: "infra_error seq1 retry infra requeues", state: wire.AttemptInfraError, leg: wire.LegQueued, run: wire.RunActive},
		{name: "lost seq1 retry infra requeues", started: true, state: wire.AttemptLost, leg: wire.LegQueued, run: wire.RunActive},
		{name: "infra_error seq2 retries_exhausted", second: true, state: wire.AttemptInfraError, leg: wire.LegErrored, reason: wire.ReasonRetriesExhausted, run: wire.RunErrored},
		{name: "lost seq2 outcome_unknown", second: true, started: true, state: wire.AttemptLost, leg: wire.LegErrored, reason: wire.ReasonOutcomeUnknown, run: wire.RunErrored},
		{name: "infra_error retry never retries_exhausted", retry: manifest.RetryNever, state: wire.AttemptInfraError, leg: wire.LegErrored, reason: wire.ReasonRetriesExhausted, run: wire.RunErrored},
		{name: "lost retry never outcome_unknown", retry: manifest.RetryNever, started: true, state: wire.AttemptLost, leg: wire.LegErrored, reason: wire.ReasonOutcomeUnknown, run: wire.RunErrored},
		{name: "unknown dispatch_unknown", state: wire.AttemptUnknown, leg: wire.LegErrored, reason: wire.ReasonDispatchUnknown, run: wire.RunErrored},
		{name: "unsolicited cancel provider_canceled", started: true, state: wire.AttemptCanceled, leg: wire.LegErrored, reason: wire.ReasonProviderCanceled, run: wire.RunErrored},
		{name: "cancel after the timeout backstop", started: true, cancelRequested: true, state: wire.AttemptCanceled, leg: wire.LegFailed, reason: wire.ReasonTimeout, run: wire.RunFailed},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			db, _ := openTemp(t)
			j := job("a")
			if c.retry != "" {
				j = neverRetry(j)
			}
			submit(t, db, runSpec("r1", j))
			l := legID("r1", "a")
			att := "att1"
			claim(t, db, l, att)
			if c.second {
				ok(t, db.FinalizeAttempt(testCtx(t), fin(att, wire.AttemptInfraError)))
				att = "att2"
				_, err := db.ClaimLeg(testCtx(t), claimIn(l, att, "cm"))
				ok(t, err)
			}
			if c.started {
				dispatch(t, db, att)
				ok(t, db.MarkStarted(testCtx(t), att, at(1), at(1)))
			}
			if c.cancelRequested {
				ok(t, db.RequestAttemptCancel(testCtx(t), att, at(2)))
			}
			ok(t, db.FinalizeAttempt(testCtx(t), fin(att, c.state)))

			got := getLeg(t, db, l)
			if got.State != c.leg || got.Reason != c.reason {
				t.Fatalf("leg = %s/%q, want %s/%q", got.State, got.Reason, c.leg, c.reason)
			}
			if a := getAttempt(t, db, att); a.State != c.state || !a.FinishedAt.Equal(at(600)) {
				t.Fatalf("attempt = %s finished %v", a.State, a.FinishedAt)
			}
			if c.leg == wire.LegQueued {
				if got.ExcludedProvider != hosted || !got.RunnableAt.Equal(at(600)) || got.AttemptID != "" {
					t.Fatalf("requeued leg = %+v, want provider excluded and runnable_at = now", got)
				}
			} else if got.AttemptID != "" || got.ResultAttemptID != att || !got.FinishedAt.Equal(at(600)) {
				t.Fatalf("terminal leg = %+v", got)
			}
			if c.leg == wire.LegFailed && c.reason == "" && (got.ExitCode == nil || *got.ExitCode != 3) {
				t.Fatalf("failed leg exit code = %v, want 3", got.ExitCode)
			}
			if r := getRun(t, db, "r1").Run; r.State != c.run {
				t.Fatalf("run = %s, want %s", r.State, c.run)
			}
			if n := len(cacheEntries(t, db)); (n == 1) != c.cache {
				t.Fatalf("cache entries = %d, want cache=%v", n, c.cache)
			}
		})
	}
}

func TestStore_FinalizeAttempt_CacheConditions(t *testing.T) {
	cases := []struct {
		name  string
		edit  func(*Finalize)
		job   manifest.Job
		cache bool
	}{
		{"all hold", func(*Finalize) {}, job("a"), true},
		{"mapped provider not equivalent", func(f *Finalize) { f.CacheAllowed = false }, job("a"), false},
		{"artifacts incomplete", func(f *Finalize) { f.ArtifactsState = wire.ArtifactsIncomplete }, job("a"), false},
		{"leg not cacheable", func(*Finalize) {}, neverRetry(job("a")), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			db, _ := openTemp(t)
			submit(t, db, runSpec("r1", c.job))
			claim(t, db, legID("r1", "a"), "att1")
			f := fin("att1", wire.AttemptPassed)
			c.edit(&f)
			ok(t, db.FinalizeAttempt(testCtx(t), f))
			entries := cacheEntries(t, db)
			if (len(entries) == 1) != c.cache {
				t.Fatalf("cache entries = %+v, want cache=%v", entries, c.cache)
			}
			if c.cache {
				e := entries[0]
				want := CacheEntry{Project: "example-app", Job: "a", InputHash: "hash-a", AttemptID: "att1",
					ProviderID: hosted, CommitSHA: "c0ffee-r1", CreatedAt: at(600), ExpiresAt: at(86400)}
				if e != want {
					t.Fatalf("entry = %+v, want %+v", e, want)
				}
			}
			if l := getLeg(t, db, legID("r1", "a")); l.State != wire.LegPassed {
				t.Fatalf("leg = %s", l.State)
			}
		})
	}
}

func TestStore_FinalizeIsIdempotent(t *testing.T) {
	db, _ := openTemp(t)
	period := QuotaPeriod{Start: t0.Add(-time.Hour), End: t0.Add(720 * time.Hour), LimitMin: 100}
	submit(t, db, runSpec("r1", job("a")))
	c := claimIn(legID("r1", "a"), "att1", hosted)
	c.Quota, c.EstMin = &period, 10
	_, err := db.ClaimLeg(testCtx(t), c)
	ok(t, err)
	f := fin("att1", wire.AttemptPassed)
	f.BilledMin, f.BillPeriod = 4, &period
	ok(t, db.FinalizeAttempt(testCtx(t), f))
	before := snapshot(t, db)
	for _, s := range []wire.AttemptState{wire.AttemptPassed, wire.AttemptFailed, wire.AttemptLost} {
		g := f
		g.State = s
		stale(t, db.FinalizeAttempt(testCtx(t), g))
	}
	if after := snapshot(t, db); after != before {
		t.Fatalf("a repeated finalize changed the database:\nbefore %s\nafter %s", before, after)
	}
	if q := quotaRow(t, db, hosted, period.Start); q.UsedMin != 4 || q.ReservedMin != 0 {
		t.Fatalf("ledger = %+v, want used 4 reserved 0", q)
	}
	if err := db.FinalizeAttempt(testCtx(t), fin("att1", wire.AttemptRunning)); err == nil || errors.Is(err, ErrStale) {
		t.Fatalf("finalize to a live state = %v, want a validation error", err)
	}
}

func TestStore_FinalizeRacesCancel_BillsOnceNoCache(t *testing.T) {
	db, path := openTemp(t)
	period := QuotaPeriod{Start: t0.Add(-time.Hour), End: t0.Add(720 * time.Hour), LimitMin: 10_000}
	setup := func(runID string) string {
		in := runSpec(runID, job("a"))
		in.Ready.Legs[0].InputHash = "hash-" + runID // no round is served by another's cache entry
		submit(t, db, in)
		att := "att-" + runID
		c := claimIn(legID(runID, "a"), att, hosted)
		c.Quota, c.EstMin, c.Capacity = &period, 10, 1000
		_, err := db.ClaimLeg(testCtx(t), c)
		ok(t, err)
		dispatch(t, db, att)
		return att
	}
	success := func(att string) Finalize {
		f := fin(att, wire.AttemptPassed)
		f.BilledMin, f.BillPeriod = 7, &period
		return f
	}
	race := func(fns ...func() error) []error {
		errs := make([]error, len(fns))
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i, fn := range fns {
			wg.Add(1)
			go func() { defer wg.Done(); <-start; errs[i] = fn() }()
		}
		close(start)
		wg.Wait()
		return errs
	}

	// The cancel commits first; then the vendor's late success arrives from
	// eight concurrent terminal polls racing a repeated cancel.
	att := setup("r1")
	ok(t, db.RequestCancel(testCtx(t), "r1", wire.CancelUser, at(100)))
	var fns []func() error
	for range 8 {
		fns = append(fns, func() error { return db.FinalizeAttempt(testCtx(t), success(att)) })
	}
	fns = append(fns, func() error { return db.RequestCancel(testCtx(t), "r1", wire.CancelUser, at(101)) })
	errs := race(fns...)
	wins := 0
	for _, err := range errs[:8] {
		if err == nil {
			wins++
		} else if !errors.Is(err, ErrStale) {
			t.Fatalf("finalize: %v", err)
		}
	}
	stale(t, errs[8])
	if wins != 1 {
		t.Fatalf("%d finalizes applied, want exactly one", wins)
	}

	// A true race between one finalize and one cancel, many times: whichever
	// lands first, the attempt is billed once and a cache entry exists only
	// when the leg passed in a run that was not canceled.
	const rounds = 20
	for i := range rounds {
		runID := "race" + string(rune('a'+i))
		a := setup(runID)
		race(func() error { return db.FinalizeAttempt(testCtx(t), success(a)) },
			func() error { return db.RequestCancel(testCtx(t), runID, wire.CancelUser, at(100)) })
		d := getRun(t, db, runID)
		passed := d.Legs[0].State == wire.LegPassed
		if passed != (d.Run.State == wire.RunPassed) || (!passed && d.Legs[0].State != wire.LegCanceled) {
			t.Fatalf("%s: leg %s run %s", runID, d.Legs[0].State, d.Run.State)
		}
		if live := d.Attempts[0].Live(); live {
			ok(t, db.FinalizeAttempt(testCtx(t), success(a))) // cancel won before the attempt ended
		}
		_, hasEntry, err := db.LookupCache(testCtx(t), "example-app", "a", "hash-"+runID, at(600))
		ok(t, err)
		if hasEntry != passed {
			t.Fatalf("%s: leg %s, cache entry %v; want an entry exactly when the leg passed", runID, d.Legs[0].State, hasEntry)
		}
	}

	// Everything above is asserted again on a fresh view of the file.
	ok(t, db.Close())
	db2, err := Open(path)
	ok(t, err)
	defer db2.Close()
	d, err := db2.GetRun(testCtx(t), "r1")
	ok(t, err)
	l, a := d.Legs[0], d.Attempts[0]
	if d.Run.State != wire.RunCanceled || l.State != wire.LegCanceled || l.Reason != wire.ReasonUser {
		t.Fatalf("after reopen: run %s leg %s/%s, want canceled", d.Run.State, l.State, l.Reason)
	}
	if a.State != wire.AttemptPassed || a.BilledMin != 7 || !a.CancelRequestedAt.Equal(at(100)) {
		t.Fatalf("after reopen: attempt = %+v, want passed, billed 7, cancel requested", a)
	}
	if l.ResultAttemptID != a.ID {
		t.Fatalf("canceled leg serves %q, want its own attempt's log", l.ResultAttemptID)
	}
	entries, err := many(testCtx(t), db2.read.QueryContext, scanCache, "SELECT "+cacheCols+" FROM cache_entries WHERE attempt_id = ?", a.ID)
	ok(t, err)
	if len(entries) != 0 {
		t.Fatalf("after reopen: cache entries for the canceled leg: %+v", entries)
	}
	q, err := db2.QuotaRow(testCtx(t), hosted, period.Start)
	ok(t, err)
	if q.UsedMin != 7*(rounds+1) || q.ReservedMin != 0 {
		t.Fatalf("after reopen: ledger = %+v, want used %d (each attempt billed once), reserved 0", q, 7*(rounds+1))
	}
}

// ---- ExpireQueuedLeg, RecordStaleResult, FailSource ----------------------

func TestStore_ExpireQueuedLeg_ArmedValue(t *testing.T) {
	db, _ := openTemp(t)
	submit(t, db, runSpec("r1", job("a"), job("b", "a")))
	l := legID("r1", "a")
	claim(t, db, l, "att1")
	ok(t, db.FinalizeAttempt(testCtx(t), fin("att1", wire.AttemptInfraError))) // requeued at at(600)
	stale(t, db.ExpireQueuedLeg(testCtx(t), l, t0, at(2000)))                  // armed before the requeue
	ok(t, db.ExpireQueuedLeg(testCtx(t), l, at(600), at(2000)))
	got := getLeg(t, db, l)
	if got.State != wire.LegErrored || got.Reason != wire.ReasonNoProvider || !got.FinishedAt.Equal(at(2000)) {
		t.Fatalf("leg = %+v, want errored (no_provider)", got)
	}
	if b := getLeg(t, db, legID("r1", "b")); b.State != wire.LegSkipped {
		t.Fatalf("dependant = %s, want skipped by Advance", b.State)
	}
	if r := getRun(t, db, "r1").Run; r.State != wire.RunErrored {
		t.Fatalf("run = %s, want errored", r.State)
	}
	stale(t, db.ExpireQueuedLeg(testCtx(t), l, at(600), at(2001)))
}

// lostWorkerAttempt claims leg a of r1 for the worker and expires its lease.
func lostWorkerAttempt(t *testing.T, db *DB, j manifest.Job) {
	t.Helper()
	submit(t, db, runSpec("r1", j))
	c := claimIn(legID("r1", "a"), "att1", worker)
	c.LeaseExpiresAt = at(60)
	_, err := db.ClaimLeg(testCtx(t), c)
	ok(t, err)
	stale(t, db.RecordStaleResult(testCtx(t), "att1", "late result", at(50))) // not lost yet
	ok(t, db.ExpireLease(testCtx(t), "att1", at(60), at(61)))
}

func assertStaleRecorded(t *testing.T, db *DB, leg wire.LegState, reason wire.LegReason) {
	t.Helper()
	if a := getAttempt(t, db, "att1"); a.State != wire.AttemptLost || a.ErrMsg != "result after the lease expired" {
		t.Fatalf("lost attempt = %s err_msg %q", a.State, a.ErrMsg)
	}
	if l := getLeg(t, db, legID("r1", "a")); l.State != leg || l.Reason != reason {
		t.Fatalf("leg = %s/%q, want %s/%q", l.State, l.Reason, leg, reason)
	}
}

func TestStore_RecordStaleResult_AfterRetryPassed(t *testing.T) {
	db, _ := openTemp(t)
	lostWorkerAttempt(t, db, job("a"))
	passLeg(t, db, legID("r1", "a"), "att2", at(300))
	ok(t, db.RecordStaleResult(testCtx(t), "att1", "result after the lease expired", at(400)))
	assertStaleRecorded(t, db, wire.LegPassed, wire.ReasonNone)
}

func TestStore_RecordStaleResult_BeforeRetryPassed(t *testing.T) {
	db, _ := openTemp(t)
	lostWorkerAttempt(t, db, job("a"))
	ok(t, db.RecordStaleResult(testCtx(t), "att1", "result after the lease expired", at(70)))
	if l := getLeg(t, db, legID("r1", "a")); l.State != wire.LegQueued || l.Reason != wire.ReasonNone {
		t.Fatalf("leg = %s/%q, want queued and untouched by the stale result", l.State, l.Reason)
	}
	passLeg(t, db, legID("r1", "a"), "att2", at(300))
	assertStaleRecorded(t, db, wire.LegPassed, wire.ReasonNone)
}

func TestStore_RecordStaleResult_LegEndedByLostAttempt(t *testing.T) {
	db, _ := openTemp(t)
	lostWorkerAttempt(t, db, neverRetry(job("a")))
	if l := getLeg(t, db, legID("r1", "a")); l.State != wire.LegErrored || l.Reason != wire.ReasonOutcomeUnknown {
		t.Fatalf("leg after the lost attempt = %s/%q, want errored (outcome_unknown) from finalize", l.State, l.Reason)
	}
	before := getLeg(t, db, legID("r1", "a"))
	ok(t, db.RecordStaleResult(testCtx(t), "att1", "result after the lease expired", at(70)))
	assertStaleRecorded(t, db, wire.LegErrored, wire.ReasonOutcomeUnknown)
	if after := getLeg(t, db, legID("r1", "a")); !after.FinishedAt.Equal(before.FinishedAt) {
		t.Fatalf("stale result changed the leg: %+v -> %+v", before, after)
	}
}

func TestStore_FailSource_ErrorsPendingRun(t *testing.T) {
	db, _ := openTemp(t)
	submit(t, db, runSpec("r1"))
	ok(t, db.FailSource(testCtx(t), "r1", wire.RunErrorManifest, "jobs.a: unknown key", at(4)))
	r := getRun(t, db, "r1").Run
	if r.State != wire.RunErrored || r.SourceState != wire.SourceFailed || r.Error != "manifest: jobs.a: unknown key" || !r.FinishedAt.Equal(at(4)) {
		t.Fatalf("run = %+v", r)
	}
	stale(t, db.FailSource(testCtx(t), "r1", wire.RunErrorSourceTimeout, "", at(5)))
	submit(t, db, runSpec("r2", job("a")))
	stale(t, db.FailSource(testCtx(t), "r2", wire.RunErrorSourceTimeout, "", at(5)))
	submit(t, db, runSpec("r3"))
	ok(t, db.FailSource(testCtx(t), "r3", wire.RunErrorSourceTimeout, "", at(600)))
	if r := getRun(t, db, "r3").Run; r.Error != "source_timeout" {
		t.Fatalf("error = %q", r.Error)
	}
}

// ---- Cross-cutting guards ------------------------------------------------

func TestStore_StaleGuardChangesNothing(t *testing.T) {
	db, _ := openTemp(t)
	ctx := testCtx(t)
	period := QuotaPeriod{Start: t0.Add(-time.Hour), End: t0.Add(720 * time.Hour), LimitMin: 10}
	_, err := db.WorkerHello(ctx, Hello{ProviderID: worker, BootID: "boot-2", Now: t0})
	ok(t, err)
	submit(t, db, runSpec("r1", job("a"), job("b"), job("c", "a"), job("d")))
	submit(t, db, runSpec("r2"))
	submit(t, db, runSpec("done", job("a")))
	ok(t, db.RequestCancel(ctx, "done", wire.CancelUser, t0))
	wc := claimIn(legID("r1", "a"), "att-w", worker)
	wc.LeaseExpiresAt = at(60)
	_, err = db.ClaimLeg(ctx, wc)
	ok(t, err)
	dispatch(t, db, "att-w")
	ok(t, db.SendLease(ctx, LeaseFence{AttemptID: "att-w", ProviderID: worker, Epoch: 1}, at(60), t0))
	claim(t, db, legID("r1", "b"), "att-h")
	ok(t, db.FinalizeAttempt(ctx, fin("att-h", wire.AttemptFailed)))

	fence := LeaseFence{AttemptID: "att-w", ProviderID: worker, Epoch: 1}
	calls := map[string]func() error{
		"MarkSourceReady on a ready run": func() error { return db.MarkSourceReady(ctx, "r1", *ready("r1", t0, job("x"))) },
		"ClaimLeg on a blocked leg":      func() error { _, err := db.ClaimLeg(ctx, claimIn(legID("r1", "c"), "att-x", hosted)); return err },
		"ClaimLeg over capacity": func() error {
			c := claimIn(legID("r1", "d"), "att-x", worker)
			c.Capacity = 1
			_, err := db.ClaimLeg(ctx, c)
			return err
		},
		"ClaimLeg over quota (lazy period row must roll back)": func() error {
			c := claimIn(legID("r1", "d"), "att-x", hosted)
			c.Quota, c.EstMin, c.HardStop = &period, 11, true
			_, err := db.ClaimLeg(ctx, c)
			return err
		},
		"MarkDispatched on a running attempt":    func() error { return db.MarkDispatched(ctx, "att-w", Dispatched{ExternalID: "x"}, t0) },
		"MarkStarted on a terminal attempt":      func() error { return db.MarkStarted(ctx, "att-h", t0, t0) },
		"SendLease with another epoch":           func() error { f := fence; f.Epoch = 2; return db.SendLease(ctx, f, at(90), t0) },
		"SendLease after expiry":                 func() error { return db.SendLease(ctx, fence, at(200), at(61)) },
		"RenewLease with another provider":       func() error { f := fence; f.ProviderID = "linux-1"; return db.RenewLease(ctx, f, at(90)) },
		"AcceptLog at a wrong offset":            func() error { return db.AcceptLog(ctx, LogAppend{Fence: fence, RawOffset: 5, NewRawOffset: 10}) },
		"RequestCancel on a canceled run":        func() error { return db.RequestCancel(ctx, "done", wire.CancelUser, t0) },
		"FinalizeAttempt on a terminal attempt":  func() error { return db.FinalizeAttempt(ctx, fin("att-h", wire.AttemptPassed)) },
		"ExpireLease armed with an old value":    func() error { return db.ExpireLease(ctx, "att-w", at(59), at(61)) },
		"RequestAttemptCancel on terminal":       func() error { return db.RequestAttemptCancel(ctx, "att-h", t0) },
		"RecordStaleResult on a running attempt": func() error { return db.RecordStaleResult(ctx, "att-w", "x", t0) },
		"ExpireQueuedLeg armed with an old value": func() error {
			return db.ExpireQueuedLeg(ctx, legID("r1", "d"), at(-5), at(2000))
		},
		"FailSource on a ready run": func() error { return db.FailSource(ctx, "r1", wire.RunErrorManifest, "", t0) },
		"WorkerHello with a smaller boot ID": func() error {
			_, err := db.WorkerHello(ctx, Hello{ProviderID: worker, BootID: "boot-1", Now: t0})
			return err
		},
		"RecordWorkerSync with another epoch": func() error { return db.RecordWorkerSync(ctx, WorkerSync{ProviderID: worker, Epoch: 7, Now: t0}) },
	}
	for name, call := range calls {
		before := snapshot(t, db)
		if err := call(); !errors.Is(err, ErrStale) {
			t.Errorf("%s: err = %v, want ErrStale", name, err)
			continue
		}
		if after := snapshot(t, db); after != before {
			t.Errorf("%s changed the database:\nbefore %s\nafter %s", name, before, after)
		}
	}
}

func TestStore_VersionBumpsOnEveryChange(t *testing.T) {
	db, _ := openTemp(t)
	ctx := testCtx(t)
	_, err := db.WorkerHello(ctx, Hello{ProviderID: worker, BootID: "boot-1", Now: t0})
	ok(t, err)
	submit(t, db, runSpec("r1"))
	last := getRun(t, db, "r1").Run.Version
	fence := LeaseFence{AttemptID: "att1", ProviderID: worker, Epoch: 1}
	steps := []struct {
		name string
		do   func() error
	}{
		{"MarkSourceReady", func() error { return db.MarkSourceReady(ctx, "r1", *ready("r1", t0, job("a"))) }},
		{"Advance", func() error { return db.Advance(ctx, "r1", t0) }},
		{"ClaimLeg", func() error {
			c := claimIn(legID("r1", "a"), "att1", worker)
			c.LeaseExpiresAt = at(60)
			_, err := db.ClaimLeg(ctx, c)
			return err
		}},
		{"MarkDispatched", func() error { return db.MarkDispatched(ctx, "att1", Dispatched{ExternalID: "att1"}, t0) }},
		{"SendLease", func() error { return db.SendLease(ctx, fence, at(60), t0) }},
		{"RenewLease", func() error { return db.RenewLease(ctx, fence, at(70)) }},
		{"MarkStarted", func() error { return db.MarkStarted(ctx, "att1", at(1), at(1)) }},
		{"AcceptLog", func() error { return db.AcceptLog(ctx, LogAppend{Fence: fence, NewRawOffset: 10, NewPublicBytes: 10}) }},
		{"ExtendLiveLeases", func() error { return db.ExtendLiveLeases(ctx, at(120)) }},
		{"RequestAttemptCancel", func() error { return db.RequestAttemptCancel(ctx, "att1", at(5)) }},
		{"FinalizeAttempt", func() error { return db.FinalizeAttempt(ctx, fin("att1", wire.AttemptPassed)) }},
	}
	for _, s := range steps {
		ok(t, s.do())
		v := getRun(t, db, "r1").Run.Version
		if v <= last {
			t.Fatalf("%s: version %d -> %d, want an increase", s.name, last, v)
		}
		last = v
	}
}

func TestStore_ExternalIDOwners_MapsVendorBuildsToAttempts(t *testing.T) {
	db, _ := openTemp(t)
	submit(t, db, runSpec("r1", job("a"), job("b")))
	claim(t, db, legID("r1", "a"), "att1")
	claim(t, db, legID("r1", "b"), "att2")
	dispatch(t, db, "att1") // records ext-att1
	owners, err := db.ExternalIDOwners(testCtx(t), hosted, []string{"ext-att1", "ext-att2", "ext-unknown"})
	ok(t, err)
	if len(owners) != 1 || owners["ext-att1"] != "att1" {
		t.Fatalf("owners = %v, want only ext-att1 -> att1 (att2 never recorded a build)", owners)
	}
	other, err := db.ExternalIDOwners(testCtx(t), "another-provider", []string{"ext-att1"})
	ok(t, err)
	if len(other) != 0 {
		t.Fatalf("owners for another provider = %v, want none", other)
	}
	none, err := db.ExternalIDOwners(testCtx(t), hosted, nil)
	ok(t, err)
	if len(none) != 0 {
		t.Fatalf("owners of no IDs = %v", none)
	}
}
