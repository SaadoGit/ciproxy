package store

import (
	"errors"
	"testing"
	"time"

	"github.com/SaadoGit/ciproxy/internal/wire"
)

// Provider health and cooldowns (§4.3, §4.4), janitor deletes and reads.

func health(t *testing.T, db *DB, id string) ProviderHealth {
	t.Helper()
	rows, err := db.ProviderHealthRows(testCtx(t))
	ok(t, err)
	for _, h := range rows {
		if h.ProviderID == id {
			return h
		}
	}
	t.Fatalf("no provider_health row for %s", id)
	return ProviderHealth{}
}

func TestStore_ProviderHealth_SeedAndProbe(t *testing.T) {
	db, _ := openTemp(t)
	ok(t, db.SeedProviderStatus(testCtx(t), hosted, []byte(`{"platforms":[{"os":"linux","arch":"amd64"}]}`)))
	h := health(t, db, hosted)
	if !h.Healthy || string(h.StatusJSON) != `{"platforms":[{"os":"linux","arch":"amd64"}]}` || !h.LastProbeAt.IsZero() {
		t.Fatalf("seeded = %+v", h)
	}
	_, err := db.RecordProviderFailure(testCtx(t), ProviderFailure{ProviderID: hosted, Class: wire.ErrClassAuth, Msg: "401", Probe: true, Now: at(10)})
	ok(t, err)
	if h := health(t, db, hosted); h.Healthy || !h.LastProbeAt.Equal(at(10)) || h.LastError != "401" {
		t.Fatalf("after auth failure = %+v", h)
	}
	ok(t, db.RecordProviderSuccess(testCtx(t), hosted, at(20)))
	if h := health(t, db, hosted); h.Healthy || h.ConsecutiveFailures != 0 || !h.LastOKAt.Equal(at(20)) {
		t.Fatalf("after success = %+v, want still unhealthy: only a probe ends an auth cooldown", h)
	}
	ok(t, db.RecordProbe(testCtx(t), hosted, []byte(`{"slots_total":4}`), at(30)))
	if h := health(t, db, hosted); !h.Healthy || h.ConsecutiveFailures != 0 || !h.LastProbeAt.Equal(at(30)) || !h.LastOKAt.Equal(at(30)) || string(h.StatusJSON) != `{"slots_total":4}` {
		t.Fatalf("after probe = %+v", h)
	}
	ok(t, db.SeedProviderStatus(testCtx(t), hosted, []byte(`{}`))) // a restart re-seeds status only
	if h := health(t, db, hosted); !h.LastOKAt.Equal(at(30)) || string(h.StatusJSON) != `{}` {
		t.Fatalf("after re-seed = %+v", h)
	}
}

func TestStore_RecordProviderFailure_CooldownTable(t *testing.T) {
	db, _ := openTemp(t)
	fail := func(id string, class wire.ErrClass, edit func(*ProviderFailure)) time.Time {
		t.Helper()
		in := ProviderFailure{ProviderID: id, Class: class, Msg: string(class), Now: t0}
		if edit != nil {
			edit(&in)
		}
		until, err := db.RecordProviderFailure(testCtx(t), in)
		ok(t, err)
		if h := health(t, db, id); !h.CooldownUntil.Equal(until) {
			t.Fatalf("returned %v, stored %v", until, h.CooldownUntil)
		}
		return until
	}
	if got := fail("p-rl", wire.ErrClassRateLimit, func(f *ProviderFailure) { f.RetryAfter = 90 * time.Second }); !got.Equal(at(90)) {
		t.Errorf("rate_limit with Retry-After = %v", got)
	}
	if got := fail("p-rl2", wire.ErrClassRateLimit, nil); !got.Equal(t0.Add(15 * time.Minute)) {
		t.Errorf("rate_limit default = %v", got)
	}
	if got := fail("p-auth", wire.ErrClassAuth, nil); !got.Equal(t0.Add(time.Hour)) || health(t, db, "p-auth").Healthy {
		t.Errorf("auth = %v", got)
	}
	for n, want := range []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 10 * time.Minute, 10 * time.Minute} {
		if got := fail("p-tr", wire.ErrClassTransient, nil); !got.Equal(t0.Add(want)) {
			t.Errorf("transient #%d = %v, want now + %v", n+1, got.Sub(t0), want)
		}
		_, err := db.write.ExecContext(testCtx(t), `UPDATE provider_health SET cooldown_until = 0 WHERE provider_id = 'p-tr'`)
		ok(t, err)
	}
	end := t0.Add(48 * time.Hour)
	if got := fail("p-q", wire.ErrClassQuota, func(f *ProviderFailure) { f.QuotaPeriodEnd = end }); !got.Equal(end) {
		t.Errorf("quota = %v", got)
	}
	// A shorter cooldown never replaces a longer one; invalid adds none.
	if got := fail("p-q", wire.ErrClassTransient, nil); !got.Equal(end) || health(t, db, "p-q").CooldownClass != wire.ErrClassQuota {
		t.Errorf("transient after quota = %v", got)
	}
	if got := fail("p-inv", wire.ErrClassInvalid, nil); !got.IsZero() || health(t, db, "p-inv").ConsecutiveFailures != 1 {
		t.Errorf("invalid = %v", got)
	}
	if _, err := db.RecordProviderFailure(testCtx(t), ProviderFailure{ProviderID: "p-x", Class: "bogus", Now: t0}); err == nil || errors.Is(err, ErrStale) {
		t.Errorf("unknown class: err = %v", err)
	}
}

func TestStore_DeleteExpiredCache(t *testing.T) {
	db, _ := openTemp(t)
	seedCache(t, db, job("a"), at(100))
	seedCache(t, db, job("b"), at(200))
	n, err := db.DeleteExpiredCache(testCtx(t), at(100))
	ok(t, err)
	if c := cacheEntries(t, db); n != 1 || len(c) != 1 || c[0].Job != "b" {
		t.Fatalf("deleted %d, left %+v", n, c)
	}
}

func TestStore_DeleteExpiredRuns_RespectsRemoteRefs(t *testing.T) {
	db, _ := openTemp(t)
	ctx := testCtx(t)
	mk := func(id string, refState string) {
		in := runSpec(id, job("a"))
		in.Ready.Legs[0].InputHash = "hash-" + id // each run executes instead of hitting another's cache entry
		submit(t, db, in)
		passLeg(t, db, legID(id, "a"), "att-"+id, at(10))
		if refState != "" {
			_, err := db.write.ExecContext(ctx, `INSERT INTO remote_refs (run_id, ref, sha, state, created_at) VALUES (?, ?, ?, ?, 0)`,
				id, "refs/heads/_ciproxy/"+id, "c0ffee-"+id, refState)
			ok(t, err)
		}
	}
	mk("old", "")
	mk("old-deleted-ref", "deleted")
	mk("old-moved-ref", "moved")
	mk("old-pushed-ref", "pushed")
	submit(t, db, runSpec("old-superseded"))
	submit(t, db, runSpec("old-superseder")) // canceled below; superseded_by points to it
	_, err := db.write.ExecContext(ctx, `UPDATE runs SET state = 'canceled', finished_at = 5, superseded_by = 'old-superseder' WHERE id = 'old-superseded'`)
	ok(t, err)
	ok(t, db.RequestCancel(ctx, "old-superseder", wire.CancelUser, at(5)))
	submit(t, db, runSpec("active", job("a")))

	n, err := db.DeleteExpiredRuns(ctx, at(11))
	ok(t, err)
	if n != 5 {
		t.Fatalf("deleted %d runs, want 5", n)
	}
	runs, err := db.ListRuns(ctx, 100)
	ok(t, err)
	left := map[string]bool{}
	for _, r := range runs {
		left[r.ID] = true
	}
	if len(left) != 2 || !left["old-pushed-ref"] || !left["active"] {
		t.Fatalf("left %v, want the run with a live remote ref and the active run", left)
	}
	var legs, attempts int
	ok(t, db.read.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM legs), (SELECT COUNT(*) FROM attempts)`).Scan(&legs, &attempts))
	if legs != 2 || attempts != 1 {
		t.Fatalf("legs %d attempts %d left, want cascaded deletes", legs, attempts)
	}
}

func TestStore_DeleteExpiredRuns_WaitsForLiveAttempts(t *testing.T) {
	db, _ := openTemp(t)
	ctx := testCtx(t)
	p, _ := periods()
	submit(t, db, runSpec("r1", job("a")))
	_, err := db.ClaimLeg(ctx, meteredClaim(legID("r1", "a"), "att1", p, 10))
	ok(t, err)
	dispatch(t, db, "att1")
	ok(t, db.RequestCancel(ctx, "r1", wire.CancelUser, at(10))) // terminal run, vendor still running

	n, err := db.DeleteExpiredRuns(ctx, at(1000))
	ok(t, err)
	if n != 0 || getRun(t, db, "r1").Run.ID != "r1" {
		t.Fatalf("deleted %d runs while an attempt was live, want 0", n)
	}
	f := fin("att1", wire.AttemptCanceled)
	f.BilledMin, f.BillPeriod, f.Now = 4, &p, at(20)
	ok(t, db.FinalizeAttempt(ctx, f))
	n, err = db.DeleteExpiredRuns(ctx, at(1000))
	ok(t, err)
	if n != 1 {
		t.Fatalf("deleted %d runs once the attempt ended, want 1", n)
	}
	if _, err := db.GetRun(ctx, "r1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetRun after delete = %v", err)
	}
	if q := quotaRow(t, db, hosted, p.Start); q.ReservedMin != 0 || q.UsedMin != 4 {
		t.Fatalf("ledger = %+v, want reserved 0 and used 4 kept as history", q)
	}
}

func TestStore_DeleteExpiredRuns_RemovesItsCacheEntries(t *testing.T) {
	db, _ := openTemp(t)
	ctx := testCtx(t)
	submit(t, db, runSpec("old", job("a")))
	passLeg(t, db, legID("old", "a"), "att-old", at(10))
	submit(t, db, runSpec("new", job("b")))
	passLeg(t, db, legID("new", "b"), "att-new", at(2000))
	if c := cacheEntries(t, db); len(c) != 2 {
		t.Fatalf("cache = %+v, want two entries", c)
	}
	n, err := db.DeleteExpiredRuns(ctx, at(1000))
	ok(t, err)
	c := cacheEntries(t, db)
	if n != 1 || len(c) != 1 || c[0].AttemptID != "att-new" {
		t.Fatalf("deleted %d runs, cache left %+v; want only the entry of the kept run", n, c)
	}
	if _, found, err := db.LookupCache(ctx, "example-app", "a", "hash-a", at(1001)); err != nil || found {
		t.Fatalf("lookup of the deleted run's entry: found=%v err=%v", found, err)
	}
}

func TestStore_Reads(t *testing.T) {
	db, _ := openTemp(t)
	ctx := testCtx(t)
	submit(t, db, runSpec("r1", job("b"), job("a")))
	submit(t, db, runSpec("r2", job("a")))
	submit(t, db, runSpec("r3", job("a")))
	ok(t, db.RequestCancel(ctx, "r3", wire.CancelUser, t0))

	q, err := db.QueuedLegs(ctx)
	ok(t, err)
	var order []string
	for _, d := range q {
		order = append(order, d.Leg.ID)
		if d.Run.ID != d.Leg.RunID {
			t.Fatalf("leg detail mismatch: %+v", d)
		}
	}
	if want := []string{"r1-a", "r1-b", "r2-a"}; len(order) != 3 || order[0] != want[0] || order[1] != want[1] || order[2] != want[2] {
		t.Fatalf("QueuedLegs = %v, want FIFO %v without canceled runs", order, want)
	}

	claim(t, db, "r1-a", "att-1")
	dispatch(t, db, "att-1")
	ok(t, db.MarkStarted(ctx, "att-1", at(0), at(0)))
	f := fin("att-1", wire.AttemptPassed)
	f.Now = at(125)
	ok(t, db.FinalizeAttempt(ctx, f))
	c := claimIn("r1-b", "att-2", worker)
	c.LeaseExpiresAt = at(60)
	_, err = db.ClaimLeg(ctx, c)
	ok(t, err)

	live, err := db.LiveAttempts(ctx, worker)
	ok(t, err)
	if len(live) != 1 || live[0].Attempt.ID != "att-2" || live[0].Leg.Job != "b" || live[0].Run.ID != "r1" {
		t.Fatalf("LiveAttempts(worker) = %+v", live)
	}
	all, err := db.LiveAttempts(ctx, "")
	ok(t, err)
	if len(all) != 1 {
		t.Fatalf("LiveAttempts(all) = %d", len(all))
	}
	dur, found, err := db.LastPassedDuration(ctx, "example-app", "a", hosted)
	ok(t, err)
	if !found || dur != 125*time.Second {
		t.Fatalf("LastPassedDuration = %v %v", dur, found)
	}
	if _, found, _ := db.LastPassedDuration(ctx, "example-app", "a", worker); found {
		t.Fatal("LastPassedDuration found a duration for another provider")
	}
	refs, err := db.ReferencedAttempts(ctx)
	ok(t, err)
	if len(refs) != 2 || !refs["att-1"] || !refs["att-2"] {
		t.Fatalf("ReferencedAttempts = %v", refs)
	}
	v, err := db.RunVersion(ctx, "r1")
	ok(t, err)
	if v != getRun(t, db, "r1").Run.Version {
		t.Fatalf("RunVersion = %d", v)
	}
	if _, err := db.RunVersion(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("RunVersion(missing) = %v", err)
	}
	if _, err := db.GetRun(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetRun(missing) = %v", err)
	}
	if _, err := db.GetAttempt(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetAttempt(missing) = %v", err)
	}
	runs, err := db.ListRuns(ctx, 2)
	ok(t, err)
	if len(runs) != 2 || runs[0].ID != "r3" || runs[1].ID != "r2" {
		t.Fatalf("ListRuns = %+v, want newest first", runs)
	}
	d := getRun(t, db, "r1")
	if len(d.Legs) != 2 || d.Legs[0].Job != "a" || len(d.Attempts) != 2 || d.Attempts[0].ID != "att-1" {
		t.Fatalf("GetRun ordering: legs %+v attempts %+v", d.Legs, d.Attempts)
	}
}
