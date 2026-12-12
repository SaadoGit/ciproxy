package store

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/SaadoGit/ciproxy/internal/manifest"
	"github.com/SaadoGit/ciproxy/internal/wire"
)

// The steps below run inside a caller's transaction. Each public transition
// composes them, so a rule (the leg machine of §4.2, the ledger of §4.4) has
// one implementation whichever transition triggers it.

// storedJob keeps the logical job name local to the hub. Ordinary jobs
// retain their original JSON, even if a user chose a shard-like name and env.
type storedJob struct {
	manifest.Job
	Group string `json:"shard_group,omitempty"`
}

// markSourceReady is MarkSourceReady inside t. Guard: run pending and active.
func (t *txn) markSourceReady(runID string, in SourceReady) error {
	run, err := one(t.ctx, t.query(), scanRun, selectRun+" WHERE id = ?", runID)
	if err != nil {
		return err
	}
	if run.SourceState != wire.SourcePending || run.State != wire.RunActive {
		return ErrStale
	}
	if err := validateLegs(in.Legs); err != nil {
		return err
	}
	if err := t.cas(`UPDATE runs SET tree_sha = ?, source_state = 'ready' WHERE id = ? AND source_state = 'pending'`,
		in.TreeSHA, runID); err != nil {
		return err
	}
	for _, l := range in.Legs {
		job, err := json.Marshal(storedJob{Job: l.Job, Group: l.Job.ShardGroup})
		if err != nil {
			return fmt.Errorf("store: leg %s job: %w", l.Job.Name, err)
		}
		after, err := json.Marshal(nonNil(l.After))
		if err != nil {
			return fmt.Errorf("store: leg %s after: %w", l.Job.Name, err)
		}
		if _, err := t.exec(`INSERT INTO legs (id, run_id, job, job_json, input_hash, cacheable, after_json, state)
			VALUES (?, ?, ?, ?, ?, ?, ?, 'blocked')`,
			l.ID, runID, l.Job.Name, string(job), l.InputHash, l.Cacheable, string(after)); err != nil {
			return err
		}
	}
	t.touch(runID)

	if in.Supersede && run.Branch != "" {
		key := []any{run.Project, run.Branch, run.Target}
		var newer string
		// Only a newer run that is ready counts: a pending one may still fail
		// its upload, and a run whose upload fails cancels nothing (§4.6).
		if err := t.row(`SELECT COALESCE(MAX(id), '') FROM runs WHERE project = ? AND branch = ? AND target = ?
			AND state = 'active' AND source_state = 'ready' AND id > ?`,
			append(key, runID), &newer); err != nil {
			return err
		}
		if newer != "" { // a newer ready run exists: this one is the one superseded
			return t.cancelRun(runID, wire.CancelSuperseded, newer, in.Now)
		}
		older, err := t.ids(`SELECT id FROM runs
			WHERE project = ? AND branch = ? AND target = ? AND state = 'active' AND id < ? ORDER BY id`,
			append(key, runID)...)
		if err != nil {
			return err
		}
		for _, id := range older {
			if err := t.cancelRun(id, wire.CancelSuperseded, runID, in.Now); err != nil {
				return err
			}
		}
	}
	return t.advance(runID, in.Now)
}

func validateLegs(legs []NewLeg) error {
	if len(legs) == 0 {
		return fmt.Errorf("store: a ready run needs at least one leg")
	}
	names := map[string]bool{}
	for _, l := range legs {
		if l.Job.Name == "" || names[l.Job.Name] {
			return fmt.Errorf("store: leg job name %q empty or repeated", l.Job.Name)
		}
		names[l.Job.Name] = true
	}
	for _, l := range legs {
		for _, dep := range l.After {
			if !names[dep] {
				return fmt.Errorf("store: leg %s is after %q, which is not in the run", l.Job.Name, dep)
			}
		}
	}
	return nil
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// ids returns the first column of every row.
func (t *txn) ids(q string, args ...any) ([]string, error) {
	return many(t.ctx, t.query(), func(scan func(...any) error) (string, error) {
		var id string
		return id, scan(&id)
	}, q, args...)
}

// advance is Advance inside t: blocked legs to a fixpoint, then the run state.
func (t *txn) advance(runID string, now time.Time) error {
	run, err := one(t.ctx, t.query(), scanRun, selectRun+" WHERE id = ?", runID)
	if err != nil {
		return err
	}
	t.touch(runID)
	if run.State != wire.RunActive || run.SourceState != wire.SourceReady {
		return nil
	}
	legs, err := many(t.ctx, t.query(), scanLeg, selectLeg+" WHERE run_id = ? ORDER BY id", runID)
	if err != nil {
		return err
	}
	byJob := map[string]*Leg{}
	for i := range legs {
		byJob[legs[i].Job] = &legs[i]
	}
	for changed := true; changed; {
		changed = false
		for i := range legs {
			l := &legs[i]
			if l.State != wire.LegBlocked {
				continue
			}
			allPassed, anyEnded := true, false
			for _, dep := range l.After {
				switch s := byJob[dep].State; {
				case s == wire.LegPassed:
				case legTerminal(s):
					allPassed, anyEnded = false, true
				default:
					allPassed = false
				}
			}
			switch {
			case anyEnded:
				if err := t.endBlocked(l, wire.LegSkipped, wire.ReasonDepFailed, "", now); err != nil {
					return err
				}
			case allPassed:
				if err := t.makeRunnable(run, l, now); err != nil {
					return err
				}
			default:
				continue
			}
			changed = true
		}
	}
	return t.deriveRunState(run, legs, now)
}

// makeRunnable: a leg whose prerequisites all passed is served from the cache
// or queued. The cache is consulted only here, so a cached child never passes
// before its parents (§4.2).
func (t *txn) makeRunnable(run Run, l *Leg, now time.Time) error {
	if l.Cacheable && !run.Flags.NoCache {
		hits, err := t.ids(`SELECT attempt_id FROM cache_entries
			WHERE project = ? AND job = ? AND input_hash = ? AND expires_at > ?`,
			run.Project, l.Job, l.InputHash, now.Unix())
		if err != nil {
			return err
		}
		if len(hits) == 1 {
			return t.endBlocked(l, wire.LegPassed, wire.ReasonCached, hits[0], now)
		}
	}
	l.State = wire.LegQueued
	return t.cas(`UPDATE legs SET state = 'queued', runnable_at = ? WHERE id = ? AND state = 'blocked'`, now.Unix(), l.ID)
}

// endBlocked ends a blocked leg as skipped or as passed from the cache.
func (t *txn) endBlocked(l *Leg, state wire.LegState, reason wire.LegReason, cachedAttempt string, now time.Time) error {
	l.State = state
	return t.cas(`UPDATE legs SET state = ?, reason = ?, result_attempt_id = ?, finished_at = ?,
		exit_code = (SELECT exit_code FROM attempts WHERE id = ?)
		WHERE id = ? AND state = 'blocked'`,
		string(state), string(reason), nullStr(cachedAttempt), now.Unix(), nullStr(cachedAttempt), l.ID)
}

// deriveRunState ends an active run once every leg is terminal (§4.2):
// canceled if cancel_reason is set, else failed if any leg failed, else
// errored if any errored, else passed.
func (t *txn) deriveRunState(run Run, legs []Leg, now time.Time) error {
	state := wire.RunPassed
	for _, l := range legs {
		switch {
		case !legTerminal(l.State):
			return nil
		case l.State == wire.LegFailed:
			state = wire.RunFailed
		case l.State == wire.LegErrored && state == wire.RunPassed:
			state = wire.RunErrored
		}
	}
	if run.CancelReason != wire.CancelNone {
		state = wire.RunCanceled
	}
	return t.cas(`UPDATE runs SET state = ?, finished_at = ? WHERE id = ? AND state = 'active'`,
		string(state), now.Unix(), run.ID)
}

// cancelRun is the shared effect of RequestCancel and supersede. Guard: run
// active. Non-terminal legs canceled, live attempts get cancel_requested_at,
// run canceled with its reason.
func (t *txn) cancelRun(runID string, reason wire.CancelReason, supersededBy string, now time.Time) error {
	legReason := wire.ReasonUser
	switch reason {
	case wire.CancelUser:
	case wire.CancelSuperseded:
		legReason = wire.ReasonSuperseded
	default:
		return fmt.Errorf("store: cancel reason %q", reason)
	}
	if err := t.cas(`UPDATE runs SET state = 'canceled', cancel_reason = ?, superseded_by = ?, finished_at = ?
		WHERE id = ? AND state = 'active'`, string(reason), nullStr(supersededBy), now.Unix(), runID); err != nil {
		return err
	}
	if _, err := t.exec(`UPDATE attempts SET cancel_requested_at = ?
		WHERE cancel_requested_at IS NULL AND state IN `+liveStates+`
		AND leg_id IN (SELECT id FROM legs WHERE run_id = ?)`, now.Unix(), runID); err != nil {
		return err
	}
	if _, err := t.exec(`UPDATE legs SET state = 'canceled', reason = ?, attempt_id = NULL, finished_at = ?
		WHERE run_id = ? AND state IN ('blocked','queued','assigned','running')`,
		string(legReason), now.Unix(), runID); err != nil {
		return err
	}
	t.touch(runID)
	return nil
}

// ensurePeriod creates the ledger row of a period on first use (lazy
// rollover, §4.4). Its end and limit follow the caller's current config.
func (t *txn) ensurePeriod(providerID string, p QuotaPeriod) error {
	_, err := t.exec(`INSERT INTO provider_quotas (provider_id, period_start, period_end, limit_min) VALUES (?, ?, ?, ?)
		ON CONFLICT (provider_id, period_start) DO UPDATE SET period_end = excluded.period_end, limit_min = excluded.limit_min`,
		providerID, p.Start.Unix(), p.End.Unix(), p.LimitMin)
	return err
}

// finalize is FinalizeAttempt inside t. Guard: attempt live.
func (t *txn) finalize(in Finalize) error {
	if !attemptTerminal(in.State) {
		return fmt.Errorf("store: finalize with non-terminal state %q", in.State)
	}
	d, err := one(t.ctx, t.query(), scanAttemptDetail, selectAttempt+" WHERE a.id = ?", in.AttemptID)
	if err != nil {
		return err
	}
	a, leg, run := d.Attempt, d.Leg, d.Run
	if !a.Live() {
		return ErrStale
	}
	if in.State == wire.AttemptUnknown { // §3.3: the reservation is committed as an estimate
		in.BilledMin, in.BilledEstimated = a.ReservedMin, true
	}
	if err := t.cas(`UPDATE attempts SET state = ?, exit_code = ?, err_class = ?, err_msg = ?, artifacts_state = ?,
		started_at = COALESCE(started_at, ?), billed_min = ?, billed_estimated = ?, finished_at = ?
		WHERE id = ? AND state IN `+liveStates,
		string(in.State), nullInt(in.ExitCode), string(in.ErrClass), in.ErrMsg, string(in.ArtifactsState),
		unix(in.StartedAt), in.BilledMin, in.BilledEstimated, in.Now.Unix(), a.ID); err != nil {
		return err
	}
	t.touch(run.ID)

	// Ledger (§4.4): the live guard above makes both of these happen once.
	if !a.ReservedPeriodStart.IsZero() {
		if _, err := t.exec(`UPDATE provider_quotas SET reserved_min = reserved_min - ?
			WHERE provider_id = ? AND period_start = ?`, a.ReservedMin, a.ProviderID, a.ReservedPeriodStart.Unix()); err != nil {
			return err
		}
	}
	if p := in.BillPeriod; p != nil {
		if err := t.ensurePeriod(a.ProviderID, *p); err != nil {
			return err
		}
		if _, err := t.exec(`UPDATE provider_quotas SET used_min = used_min + ? WHERE provider_id = ? AND period_start = ?`,
			in.BilledMin, a.ProviderID, p.Start.Unix()); err != nil {
			return err
		}
	}

	// A canceled (or otherwise ended) leg stays as it is: the late attempt is
	// billed above and writes no cache entry (§4.2).
	if leg.AttemptID != a.ID || legTerminal(leg.State) {
		return nil
	}
	state, reason, requeue := legOutcome(a, leg, in.State)
	if requeue {
		if err := t.cas(`UPDATE legs SET state = 'queued', attempt_id = NULL, excluded_provider = ?, runnable_at = ?
			WHERE id = ? AND attempt_id = ?`, a.ProviderID, in.Now.Unix(), leg.ID, a.ID); err != nil {
			return err
		}
		return t.advance(run.ID, in.Now)
	}
	var exit any
	if state == wire.LegPassed || state == wire.LegFailed {
		exit = nullInt(in.ExitCode)
	}
	if err := t.cas(`UPDATE legs SET state = ?, reason = ?, attempt_id = NULL, result_attempt_id = ?, exit_code = ?,
		finished_at = ? WHERE id = ? AND attempt_id = ?`,
		string(state), string(reason), a.ID, exit, in.Now.Unix(), leg.ID, a.ID); err != nil {
		return err
	}
	// Cache entry only when every condition of §4.5 holds. The run is active
	// here (a canceled run has no live leg), but the reason is checked anyway.
	if state == wire.LegPassed && leg.Cacheable && run.CancelReason == wire.CancelNone &&
		in.ArtifactsState != wire.ArtifactsIncomplete && in.CacheAllowed {
		if _, err := t.exec(`INSERT INTO cache_entries (`+cacheCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (project, job, input_hash) DO UPDATE SET attempt_id = excluded.attempt_id,
			provider_id = excluded.provider_id, commit_sha = excluded.commit_sha,
			created_at = excluded.created_at, expires_at = excluded.expires_at`,
			run.Project, leg.Job, leg.InputHash, a.ID, a.ProviderID, run.CommitSHA,
			in.Now.Unix(), unix0(in.CacheExpiresAt)); err != nil {
			return err
		}
	}
	return t.advance(run.ID, in.Now)
}

// legOutcome is the attempt-outcome half of the §4.2 table.
func legOutcome(a Attempt, leg Leg, s wire.AttemptState) (wire.LegState, wire.LegReason, bool) {
	switch s {
	case wire.AttemptPassed:
		return wire.LegPassed, wire.ReasonNone, false
	case wire.AttemptFailed:
		return wire.LegFailed, wire.ReasonNone, false // a real result: never retried
	case wire.AttemptInfraError, wire.AttemptLost:
		if a.Seq == 1 && leg.JobSpec.Retry != manifest.RetryNever {
			return wire.LegQueued, wire.ReasonNone, true
		}
		if s == wire.AttemptLost {
			return wire.LegErrored, wire.ReasonOutcomeUnknown, false
		}
		return wire.LegErrored, wire.ReasonRetriesExhausted, false
	case wire.AttemptUnknown:
		return wire.LegErrored, wire.ReasonDispatchUnknown, false
	default: // canceled while the leg is live: the run was not canceled
		if !a.CancelRequestedAt.IsZero() {
			// Only the timeout backstop (RequestAttemptCancel) requests a
			// cancel on a live leg: the job overran its timeout.
			return wire.LegFailed, wire.ReasonTimeout, false
		}
		return wire.LegErrored, wire.ReasonProviderCanceled, false
	}
}

// attemptCAS runs a guarded UPDATE about one attempt and bumps its run.
func (t *txn) attemptCAS(attemptID, q string, args ...any) error {
	if err := t.cas(q, args...); err != nil {
		return err
	}
	var runID string
	if err := t.row(`SELECT l.run_id FROM attempts a JOIN legs l ON l.id = a.leg_id WHERE a.id = ?`,
		[]any{attemptID}, &runID); err != nil {
		return err
	}
	t.touch(runID)
	return nil
}

// cooldown is the §4.4 cooldown table for the n-th consecutive failure: the
// end of the cooldown (zero for none) and whether the provider turns unhealthy.
func cooldown(in ProviderFailure, n int) (time.Time, bool, error) {
	switch in.Class {
	case wire.ErrClassRateLimit:
		d := in.RetryAfter
		if d <= 0 {
			d = 15 * time.Minute
		}
		return in.Now.Add(d), false, nil
	case wire.ErrClassAuth:
		return in.Now.Add(time.Hour), true, nil
	case wire.ErrClassTransient:
		d := 10 * time.Minute
		if n <= 5 { // 30s × 2^(n−1) stays under the 10m cap up to n = 5
			d = min(30*time.Second<<(n-1), d)
		}
		return in.Now.Add(d), false, nil
	case wire.ErrClassQuota:
		return in.QuotaPeriodEnd, false, nil
	case wire.ErrClassInvalid:
		return time.Time{}, false, nil
	}
	return time.Time{}, false, fmt.Errorf("store: provider failure class %q", in.Class)
}
