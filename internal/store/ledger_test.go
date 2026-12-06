package store

import (
	"sync"
	"testing"
	"time"

	"github.com/SaadoGit/ciproxy/internal/wire"
)

// Quota ledger inside ClaimLeg and FinalizeAttempt (DESIGN §4.4).

func periods() (QuotaPeriod, QuotaPeriod) {
	p1 := QuotaPeriod{Start: t0.Add(-24 * time.Hour), End: t0.Add(time.Hour), LimitMin: 100}
	p2 := QuotaPeriod{Start: p1.End, End: p1.End.Add(720 * time.Hour), LimitMin: 100}
	return p1, p2
}

func meteredClaim(leg, attempt string, p QuotaPeriod, est float64) Claim {
	c := claimIn(leg, attempt, hosted)
	c.Quota, c.EstMin, c.HardStop = &p, est, true
	return c
}

func TestStore_ClaimLeg_QuotaAdmission(t *testing.T) {
	db, _ := openTemp(t)
	p := QuotaPeriod{Start: t0.Add(-time.Hour), End: t0.Add(720 * time.Hour), LimitMin: 30}
	submit(t, db, runSpec("r1", job("a"), job("b"), job("c"), job("d")))

	if q := quotaRow(t, db, hosted, p.Start); q.LimitMin != 0 || q.ProviderID != hosted || !q.PeriodStart.Equal(p.Start) {
		t.Fatalf("missing row reads as %+v, want zero usage with its key", q)
	}
	a, err := db.ClaimLeg(testCtx(t), meteredClaim(legID("r1", "a"), "att-a", p, 20))
	ok(t, err)
	if a.ReservedMin != 20 || !a.ReservedPeriodStart.Equal(p.Start) {
		t.Fatalf("attempt reservation = %v in %v", a.ReservedMin, a.ReservedPeriodStart)
	}
	if q := quotaRow(t, db, hosted, p.Start); q.LimitMin != 30 || q.ReservedMin != 20 || !q.PeriodEnd.Equal(p.End) {
		t.Fatalf("lazily created period = %+v", q)
	}
	// used + reserved + est ≤ limit: equality is admitted, one more minute is not.
	_, err = db.ClaimLeg(testCtx(t), meteredClaim(legID("r1", "b"), "att-b", p, 10))
	ok(t, err)
	_, err = db.ClaimLeg(testCtx(t), meteredClaim(legID("r1", "c"), "att-c", p, 0.5))
	stale(t, err)
	// Without hard_stop the ledger admits and records the overage.
	soft := meteredClaim(legID("r1", "c"), "att-c", p, 5)
	soft.HardStop = false
	_, err = db.ClaimLeg(testCtx(t), soft)
	ok(t, err)
	if q := quotaRow(t, db, hosted, p.Start); q.ReservedMin != 35 {
		t.Fatalf("reserved = %v, want 35 (overage recorded)", q.ReservedMin)
	}
	// Used minutes count too.
	ok(t, db.SetUsedMinutes(testCtx(t), hosted, p, 0, at(1)))
	f := fin("att-a", wire.AttemptPassed)
	f.BilledMin, f.BillPeriod = 25, &p
	ok(t, db.FinalizeAttempt(testCtx(t), f)) // used 25, reserved 15
	_, err = db.ClaimLeg(testCtx(t), meteredClaim(legID("r1", "d"), "att-d", p, 1))
	stale(t, err)
	// An unmetered claim reserves nothing.
	submit(t, db, runSpec("r2", job("u"))) // job a would hit att-a's cache entry
	u := claim(t, db, legID("r2", "u"), "att-u")
	if u.ReservedMin != 0 || !u.ReservedPeriodStart.IsZero() {
		t.Fatalf("unmetered attempt = %+v", u)
	}
}

func TestLedger_ReservationReleasedInItsOwnPeriod(t *testing.T) {
	db, _ := openTemp(t)
	p1, p2 := periods()
	submit(t, db, runSpec("r1", job("a")))
	_, err := db.ClaimLeg(testCtx(t), meteredClaim(legID("r1", "a"), "att1", p1, 10))
	ok(t, err)
	dispatch(t, db, "att1")
	// The run is canceled after the reset; the vendor run ends in P2.
	ok(t, db.RequestCancel(testCtx(t), "r1", wire.CancelUser, p2.Start.Add(time.Minute)))
	f := fin("att1", wire.AttemptCanceled)
	f.BilledMin, f.BillPeriod, f.Now = 7, &p2, p2.Start.Add(5*time.Minute)
	ok(t, db.FinalizeAttempt(testCtx(t), f))

	if q := quotaRow(t, db, hosted, p1.Start); q.ReservedMin != 0 || q.UsedMin != 0 {
		t.Fatalf("P1 = %+v, want the reservation released and nothing billed", q)
	}
	if q := quotaRow(t, db, hosted, p2.Start); q.UsedMin != 7 || q.ReservedMin != 0 || q.LimitMin != 100 {
		t.Fatalf("P2 = %+v, want billed 7 into the period of finished_at", q)
	}
}

func TestLedger_RepeatedTerminalPollBillsOnce(t *testing.T) {
	db, _ := openTemp(t)
	p, _ := periods()
	submit(t, db, runSpec("r1", job("a"), job("b")))
	_, err := db.ClaimLeg(testCtx(t), meteredClaim(legID("r1", "a"), "att-a", p, 10))
	ok(t, err)
	_, err = db.ClaimLeg(testCtx(t), meteredClaim(legID("r1", "b"), "att-b", p, 10))
	ok(t, err)
	f := fin("att-a", wire.AttemptPassed)
	f.BilledMin, f.BillPeriod = 3, &p

	for range 5 { // sequential polls of the same terminal phase
		_ = db.FinalizeAttempt(testCtx(t), f)
	}
	g := fin("att-b", wire.AttemptFailed)
	g.BilledMin, g.BillPeriod = 4, &p
	var wg sync.WaitGroup
	for range 16 { // concurrent ones
		wg.Add(1)
		go func() { defer wg.Done(); _ = db.FinalizeAttempt(testCtx(t), g) }()
	}
	wg.Wait()
	if q := quotaRow(t, db, hosted, p.Start); q.UsedMin != 7 || q.ReservedMin != 0 {
		t.Fatalf("ledger = %+v, want used 7 (3 + 4 once each), reserved 0", q)
	}
}

func TestStore_FinalizeAttempt_UnknownCommitsReservationAsEstimate(t *testing.T) {
	db, _ := openTemp(t)
	p, _ := periods()
	submit(t, db, runSpec("r1", job("a")))
	_, err := db.ClaimLeg(testCtx(t), meteredClaim(legID("r1", "a"), "att1", p, 12))
	ok(t, err)
	f := fin("att1", wire.AttemptUnknown)
	f.BilledMin, f.BilledEstimated, f.BillPeriod = 99, false, &p // ignored for unknown
	ok(t, db.FinalizeAttempt(testCtx(t), f))
	if got := getAttempt(t, db, "att1"); got.BilledMin != 12 || !got.BilledEstimated {
		t.Fatalf("attempt = %+v, want billed 12 estimated", got)
	}
	if q := quotaRow(t, db, hosted, p.Start); q.UsedMin != 12 || q.ReservedMin != 0 {
		t.Fatalf("ledger = %+v", q)
	}
}

func TestStore_SetUsedMinutes_CreatesPeriodAndSets(t *testing.T) {
	db, _ := openTemp(t)
	p, _ := periods()
	ok(t, db.SetUsedMinutes(testCtx(t), hosted, p, 42.5, at(9)))
	q := quotaRow(t, db, hosted, p.Start)
	if q.UsedMin != 42.5 || q.LimitMin != 100 || !q.AdjustedAt.Equal(at(9)) || !q.PeriodEnd.Equal(p.End) {
		t.Fatalf("period = %+v", q)
	}
	ok(t, db.SetUsedMinutes(testCtx(t), hosted, p, 1, at(10)))
	if q := quotaRow(t, db, hosted, p.Start); q.UsedMin != 1 {
		t.Fatalf("used = %v after a second adjustment", q.UsedMin)
	}
}
