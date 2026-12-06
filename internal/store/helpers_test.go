package store

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/SaadoGit/ciproxy/internal/manifest"
	"github.com/SaadoGit/ciproxy/internal/wire"
)

// Shared fixtures for the store tests. Every test runs on a real SQLite file
// in t.TempDir() and passes its own times: the store reads no clock.

var t0 = time.Unix(1_800_000_000, 0).UTC()

func at(sec int) time.Time { return t0.Add(time.Duration(sec) * time.Second) }

const (
	hosted = "gha"   // a hosted provider ID
	worker = "mac-1" // a worker provider ID
)

func job(name string, after ...string) manifest.Job {
	dedupe := true
	return manifest.Job{Name: name, Run: []string{"make test"}, After: after, Retry: manifest.RetryInfra, Dedupe: &dedupe}
}

func neverRetry(j manifest.Job) manifest.Job {
	j.Retry = manifest.RetryNever
	return j
}

func legID(runID, job string) string { return runID + "-" + job }

func ready(runID string, now time.Time, jobs ...manifest.Job) *SourceReady {
	r := &SourceReady{TreeSHA: "tree-" + runID, Now: now} // supersede tests opt in
	for _, j := range jobs {
		r.Legs = append(r.Legs, NewLeg{ID: legID(runID, j.Name), Job: j, InputHash: "hash-" + j.Name,
			Cacheable: j.Retry != manifest.RetryNever, After: j.After})
	}
	return r
}

// runSpec is a run on branch "feature": ready with jobs, or pending without.
func runSpec(id string, jobs ...manifest.Job) NewRun {
	in := NewRun{ID: id, SubmissionID: "sub-" + id, Project: "example-app", Target: "full",
		Branch: "feature", CommitSHA: "c0ffee-" + id, Now: t0}
	if len(jobs) > 0 {
		in.Ready = ready(id, t0, jobs...)
	}
	return in
}

func submit(t *testing.T, db *DB, in NewRun) Run {
	t.Helper()
	run, created, err := db.SubmitRun(testCtx(t), in)
	if err != nil || !created {
		t.Fatalf("SubmitRun(%s): created=%v err=%v", in.ID, created, err)
	}
	return run
}

func getRun(t *testing.T, db *DB, id string) RunDetail {
	t.Helper()
	d, err := db.GetRun(testCtx(t), id)
	if err != nil {
		t.Fatalf("GetRun(%s): %v", id, err)
	}
	return d
}

func getLeg(t *testing.T, db *DB, id string) Leg {
	t.Helper()
	l, err := one(testCtx(t), db.read.QueryContext, scanLeg, selectLeg+" WHERE id = ?", id)
	if err != nil {
		t.Fatalf("leg %s: %v", id, err)
	}
	return l
}

func getAttempt(t *testing.T, db *DB, id string) Attempt {
	t.Helper()
	d, err := db.GetAttempt(testCtx(t), id)
	if err != nil {
		t.Fatalf("GetAttempt(%s): %v", id, err)
	}
	return d.Attempt
}

func claimIn(leg, attempt, provider string) Claim {
	return Claim{LegID: leg, AttemptID: attempt, ProviderID: provider, Platform: "linux/amd64", Capacity: 8, Now: t0}
}

func claim(t *testing.T, db *DB, leg, attempt string) Attempt {
	t.Helper()
	a, err := db.ClaimLeg(testCtx(t), claimIn(leg, attempt, hosted))
	if err != nil {
		t.Fatalf("ClaimLeg(%s, %s): %v", leg, attempt, err)
	}
	return a
}

func dispatch(t *testing.T, db *DB, attempt string) {
	t.Helper()
	ok(t, db.MarkDispatched(testCtx(t), attempt, Dispatched{ExternalID: "ext-" + attempt, URL: "https://ci.example.com/" + attempt}, t0))
}

// fin is a finalize at at(600) with every cache condition the caller controls met.
func fin(attempt string, s wire.AttemptState) Finalize {
	exit := 0
	if s == wire.AttemptFailed {
		exit = 3
	}
	return Finalize{AttemptID: attempt, State: s, ExitCode: &exit, ArtifactsState: wire.ArtifactsComplete,
		CacheAllowed: true, CacheExpiresAt: at(86400), Now: at(600)}
}

func ok(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func stale(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, ErrStale) {
		t.Fatalf("err = %v, want ErrStale", err)
	}
}

func cacheEntries(t *testing.T, db *DB) []CacheEntry {
	t.Helper()
	c, err := many(testCtx(t), db.read.QueryContext, scanCache, "SELECT "+cacheCols+" FROM cache_entries ORDER BY job")
	ok(t, err)
	return c
}

func quotaRow(t *testing.T, db *DB, provider string, start time.Time) ProviderQuota {
	t.Helper()
	q, err := db.QuotaRow(testCtx(t), provider, start)
	ok(t, err)
	return q
}

// snapshot renders every row of every table, plus user_version, so a test
// can prove a call changed nothing at all.
func snapshot(t *testing.T, db *DB) string {
	t.Helper()
	ctx := testCtx(t)
	var b strings.Builder
	var v int
	ok(t, db.read.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v))
	fmt.Fprintf(&b, "user_version=%d\n", v)
	tables, err := many(ctx, db.read.QueryContext, func(scan func(...any) error) (string, error) {
		var n string
		return n, scan(&n)
	}, "SELECT name FROM sqlite_master WHERE type = 'table' ORDER BY name")
	ok(t, err)
	for _, tbl := range tables {
		rows, err := db.read.QueryContext(ctx, "SELECT * FROM "+tbl+" ORDER BY rowid")
		ok(t, err)
		cols, err := rows.Columns()
		ok(t, err)
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			ok(t, rows.Scan(ptrs...))
			fmt.Fprintf(&b, "%s %v\n", tbl, vals)
		}
		ok(t, rows.Err())
		_ = rows.Close()
	}
	return b.String()
}
