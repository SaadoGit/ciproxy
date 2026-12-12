package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/SaadoGit/ciproxy/internal/wire"
)

// ---- Writer transactions --------------------------------------------------

// txn is one writer transaction (BEGIN IMMEDIATE through the DSN's _txlock).
// Every run it touches gets exactly one version++ just before COMMIT.
type txn struct {
	tx      *sql.Tx
	ctx     context.Context
	touched map[string]bool
}

// update runs fn in one writer transaction. Any error from fn, ErrStale
// included, rolls back everything fn wrote: a failed guard changes nothing.
func (db *DB) update(ctx context.Context, fn func(*txn) error) error {
	tx, err := db.write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: begin: %w", err)
	}
	t := &txn{tx: tx, ctx: ctx, touched: map[string]bool{}}
	if err := fn(t); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := t.flush(); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: commit: %w", err)
	}
	return nil
}

func (t *txn) touch(runID string) { t.touched[runID] = true }

// flush applies the pending version bumps now, for a transition that returns
// a run it changed; update calls it again at commit for anything touched since.
func (t *txn) flush() error {
	for id := range t.touched {
		if _, err := t.exec(`UPDATE runs SET version = version + 1 WHERE id = ?`, id); err != nil {
			return err
		}
	}
	clear(t.touched)
	return nil
}

func (t *txn) query() queryFn { return t.tx.QueryContext }

// exec runs one statement and returns the number of rows it changed.
func (t *txn) exec(q string, args ...any) (int64, error) {
	res, err := t.tx.ExecContext(t.ctx, q, args...)
	if err != nil {
		return 0, fmt.Errorf("store: %w", err)
	}
	return res.RowsAffected()
}

// cas runs a guarded UPDATE: when no row matched, the guard failed.
func (t *txn) cas(q string, args ...any) error {
	n, err := t.exec(q, args...)
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrStale
	}
	return nil
}

// row scans one row of a query that always returns one (COUNT, MAX).
func (t *txn) row(q string, args []any, dest ...any) error {
	if err := t.tx.QueryRowContext(t.ctx, q, args...).Scan(dest...); err != nil {
		return fmt.Errorf("store: %w", err)
	}
	return nil
}

// ---- Queries shared by the read pool and transactions ---------------------

// queryFn is the QueryContext method of the read pool or of a transaction.
type queryFn = func(context.Context, string, ...any) (*sql.Rows, error)

func many[T any](ctx context.Context, q queryFn, scan func(func(...any) error) (T, error), query string, args ...any) ([]T, error) {
	rows, err := q(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}
	defer rows.Close()
	var out []T
	for rows.Next() {
		v, err := scan(rows.Scan)
		if err != nil {
			return nil, fmt.Errorf("store: scan: %w", err)
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}
	return out, nil
}

// one returns the first row, or ErrNotFound.
func one[T any](ctx context.Context, q queryFn, scan func(func(...any) error) (T, error), query string, args ...any) (T, error) {
	all, err := many(ctx, q, scan, query, args...)
	if err != nil || len(all) == 0 {
		var zero T
		if err == nil {
			err = ErrNotFound
		}
		return zero, err
	}
	return all[0], nil
}

// ---- Times ---------------------------------------------------------------

// unix is a nullable time column value: zero is NULL.
func unix(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.Unix()
}

// unix0 is a NOT NULL time column value: zero is 0.
func unix0(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

// fromUnix reads a time column: NULL and 0 read as the zero time.
func fromUnix(n sql.NullInt64) time.Time {
	if !n.Valid || n.Int64 == 0 {
		return time.Time{}
	}
	return time.Unix(n.Int64, 0).UTC()
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nullInt(p *int) any {
	if p == nil {
		return nil
	}
	return int64(*p)
}

func intPtr(n sql.NullInt64) *int {
	if !n.Valid {
		return nil
	}
	v := int(n.Int64)
	return &v
}

func rawJSON(b json.RawMessage) string {
	if len(b) == 0 {
		return "{}"
	}
	return string(b)
}

// ---- Row scanners --------------------------------------------------------

func prefixed(p, cols string) string {
	parts := strings.Split(cols, ", ")
	for i := range parts {
		parts[i] = p + parts[i]
	}
	return strings.Join(parts, ", ")
}

const (
	runCols = "id, submission_id, project, target, branch, commit_sha, tree_sha, source_state, state, " +
		"cancel_reason, superseded_by, error, flags_json, remote_json, version, created_at, finished_at, " +
		"title, description, client"
	legCols = "id, run_id, job, job_json, input_hash, cacheable, after_json, state, reason, attempt_id, " +
		"result_attempt_id, excluded_provider, exit_code, status_reported, runnable_at, finished_at"
	attemptCols = "id, leg_id, seq, provider_id, platform, state, cancel_requested_at, err_class, err_msg, " +
		"external_id, external_url, handle_json, session_epoch, lease_acked, lease_expires_at, " +
		"raw_input_offset, public_log_bytes, log_complete, artifacts_state, reserved_min, " +
		"reserved_period_start, billed_min, billed_estimated, exit_code, created_at, started_at, finished_at"
	workerCols = "provider_id, boot_id, session_epoch, version, os, arch, docker, tags_json, slots, accepting, " +
		"cpu, mem_free_mb, disk_free_mb, last_seen_at, docker_only, reject_reason, container_platform"
	healthCols = "provider_id, healthy, cooldown_until, cooldown_class, consecutive_failures, last_error, " +
		"last_probe_at, last_ok_at, status_json, disabled"
	quotaCols = "provider_id, period_start, period_end, limit_min, used_min, reserved_min, adjusted_at"
	cacheCols = "project, job, input_hash, attempt_id, provider_id, commit_sha, created_at, expires_at"
)

var (
	selectRun         = "SELECT " + runCols + " FROM runs"
	selectLeg         = "SELECT " + legCols + " FROM legs"
	selectLegDetail   = "SELECT " + prefixed("l.", legCols) + ", " + prefixed("r.", runCols) + " FROM legs l JOIN runs r ON r.id = l.run_id"
	selectAttemptOnly = "SELECT " + prefixed("a.", attemptCols) + " FROM attempts a JOIN legs l ON l.id = a.leg_id"
	selectAttempt     = "SELECT " + prefixed("a.", attemptCols) + ", " + prefixed("l.", legCols) + ", " +
		prefixed("r.", runCols) + " FROM attempts a JOIN legs l ON l.id = a.leg_id JOIN runs r ON r.id = l.run_id"
	selectWorker = "SELECT " + workerCols + " FROM workers"
)

type runScan struct {
	r                 Run
	supersededBy      sql.NullString
	flags, remote     string
	created, finished sql.NullInt64
}

func (s *runScan) dest() []any {
	r := &s.r
	return []any{&r.ID, &r.SubmissionID, &r.Project, &r.Target, &r.Branch, &r.CommitSHA, &r.TreeSHA,
		&r.SourceState, &r.State, &r.CancelReason, &s.supersededBy, &r.Error, &s.flags, &s.remote,
		&r.Version, &s.created, &s.finished, &r.Title, &r.Description, &r.Client}
}

func (s *runScan) value() (Run, error) {
	r := s.r
	r.SupersededBy = s.supersededBy.String
	if err := json.Unmarshal([]byte(s.flags), &r.Flags); err != nil {
		return Run{}, fmt.Errorf("run %s flags_json: %w", r.ID, err)
	}
	r.RemoteJSON = json.RawMessage(s.remote)
	r.CreatedAt, r.FinishedAt = fromUnix(s.created), fromUnix(s.finished)
	return r, nil
}

type legScan struct {
	l                      Leg
	jobJSON, after         string
	attempt, result        sql.NullString
	exit                   sql.NullInt64
	runnableAt, finishedAt sql.NullInt64
}

func (s *legScan) dest() []any {
	l := &s.l
	return []any{&l.ID, &l.RunID, &l.Job, &s.jobJSON, &l.InputHash, &l.Cacheable, &s.after, &l.State,
		&l.Reason, &s.attempt, &s.result, &l.ExcludedProvider, &s.exit, &l.StatusReported,
		&s.runnableAt, &s.finishedAt}
}

func (s *legScan) value() (Leg, error) {
	l := s.l
	var stored storedJob
	if err := json.Unmarshal([]byte(s.jobJSON), &stored); err != nil {
		return Leg{}, fmt.Errorf("leg %s job_json: %w", l.ID, err)
	}
	l.JobSpec = stored.Job
	l.JobSpec.ShardGroup = stored.Group
	if err := json.Unmarshal([]byte(s.after), &l.After); err != nil {
		return Leg{}, fmt.Errorf("leg %s after_json: %w", l.ID, err)
	}
	l.AttemptID, l.ResultAttemptID = s.attempt.String, s.result.String
	l.ExitCode = intPtr(s.exit)
	l.RunnableAt, l.FinishedAt = fromUnix(s.runnableAt), fromUnix(s.finishedAt)
	return l, nil
}

type attemptScan struct {
	a                                Attempt
	cancelAt, leaseAt, periodStart   sql.NullInt64
	created, started, finished, exit sql.NullInt64
	handle                           string
}

func (s *attemptScan) dest() []any {
	a := &s.a
	return []any{&a.ID, &a.LegID, &a.Seq, &a.ProviderID, &a.Platform, &a.State, &s.cancelAt, &a.ErrClass,
		&a.ErrMsg, &a.ExternalID, &a.ExternalURL, &s.handle, &a.SessionEpoch, &a.LeaseAcked, &s.leaseAt,
		&a.RawInputOffset, &a.PublicLogBytes, &a.LogComplete, &a.ArtifactsState, &a.ReservedMin,
		&s.periodStart, &a.BilledMin, &a.BilledEstimated, &s.exit, &s.created, &s.started, &s.finished}
}

func (s *attemptScan) value() Attempt {
	a := s.a
	a.HandleData = json.RawMessage(s.handle)
	a.CancelRequestedAt, a.LeaseExpiresAt = fromUnix(s.cancelAt), fromUnix(s.leaseAt)
	a.ReservedPeriodStart = fromUnix(s.periodStart)
	a.ExitCode = intPtr(s.exit)
	a.CreatedAt, a.StartedAt, a.FinishedAt = fromUnix(s.created), fromUnix(s.started), fromUnix(s.finished)
	return a
}

func scanRun(scan func(...any) error) (Run, error) {
	var s runScan
	if err := scan(s.dest()...); err != nil {
		return Run{}, err
	}
	return s.value()
}

func scanLeg(scan func(...any) error) (Leg, error) {
	var s legScan
	if err := scan(s.dest()...); err != nil {
		return Leg{}, err
	}
	return s.value()
}

func scanAttempt(scan func(...any) error) (Attempt, error) {
	var s attemptScan
	if err := scan(s.dest()...); err != nil {
		return Attempt{}, err
	}
	return s.value(), nil
}

func scanLegDetail(scan func(...any) error) (LegDetail, error) {
	var l legScan
	var r runScan
	if err := scan(append(l.dest(), r.dest()...)...); err != nil {
		return LegDetail{}, err
	}
	leg, err := l.value()
	if err != nil {
		return LegDetail{}, err
	}
	run, err := r.value()
	return LegDetail{Leg: leg, Run: run}, err
}

func scanAttemptDetail(scan func(...any) error) (AttemptDetail, error) {
	var a attemptScan
	var l legScan
	var r runScan
	if err := scan(append(append(a.dest(), l.dest()...), r.dest()...)...); err != nil {
		return AttemptDetail{}, err
	}
	leg, err := l.value()
	if err != nil {
		return AttemptDetail{}, err
	}
	run, err := r.value()
	return AttemptDetail{Attempt: a.value(), Leg: leg, Run: run}, err
}

func scanWorker(scan func(...any) error) (Worker, error) {
	var w Worker
	var tags string
	var cpu sql.NullFloat64
	var mem, disk, seen sql.NullInt64
	if err := scan(&w.ProviderID, &w.BootID, &w.SessionEpoch, &w.Version, &w.Caps.OS, &w.Caps.Arch,
		&w.Caps.Docker, &tags, &w.Caps.Slots, &w.Load.Accepting, &cpu, &mem, &disk, &seen,
		&w.Caps.DockerOnly, &w.Load.Reason, &w.Caps.ContainerPlatform); err != nil {
		return Worker{}, err
	}
	if err := json.Unmarshal([]byte(tags), &w.Caps.Tags); err != nil {
		return Worker{}, fmt.Errorf("worker %s tags_json: %w", w.ProviderID, err)
	}
	w.Load.CPU, w.Load.MemFreeMB, w.Load.DiskFreeMB = cpu.Float64, mem.Int64, disk.Int64
	w.LastSeenAt = fromUnix(seen)
	return w, nil
}

func scanHealth(scan func(...any) error) (ProviderHealth, error) {
	var h ProviderHealth
	var until, probe, ok sql.NullInt64
	var status string
	if err := scan(&h.ProviderID, &h.Healthy, &until, &h.CooldownClass, &h.ConsecutiveFailures,
		&h.LastError, &probe, &ok, &status, &h.Disabled); err != nil {
		return ProviderHealth{}, err
	}
	h.CooldownUntil, h.LastProbeAt, h.LastOKAt = fromUnix(until), fromUnix(probe), fromUnix(ok)
	h.StatusJSON = json.RawMessage(status)
	return h, nil
}

func scanQuota(scan func(...any) error) (ProviderQuota, error) {
	var q ProviderQuota
	var start, end, adjusted sql.NullInt64
	if err := scan(&q.ProviderID, &start, &end, &q.LimitMin, &q.UsedMin, &q.ReservedMin, &adjusted); err != nil {
		return ProviderQuota{}, err
	}
	q.PeriodStart, q.PeriodEnd, q.AdjustedAt = fromUnix(start), fromUnix(end), fromUnix(adjusted)
	return q, nil
}

func scanCache(scan func(...any) error) (CacheEntry, error) {
	var c CacheEntry
	var created, expires sql.NullInt64
	if err := scan(&c.Project, &c.Job, &c.InputHash, &c.AttemptID, &c.ProviderID, &c.CommitSHA, &created, &expires); err != nil {
		return CacheEntry{}, err
	}
	c.CreatedAt, c.ExpiresAt = fromUnix(created), fromUnix(expires)
	return c, nil
}

// ---- State helpers -------------------------------------------------------

func legTerminal(s wire.LegState) bool {
	switch s {
	case wire.LegPassed, wire.LegFailed, wire.LegErrored, wire.LegCanceled, wire.LegSkipped:
		return true
	}
	return false
}

func attemptTerminal(s wire.AttemptState) bool {
	switch s {
	case wire.AttemptPassed, wire.AttemptFailed, wire.AttemptInfraError, wire.AttemptCanceled,
		wire.AttemptLost, wire.AttemptUnknown:
		return true
	}
	return false
}

// liveStates is the SQL list of live attempt states (attempts_one_live).
const liveStates = "('dispatching','running')"
