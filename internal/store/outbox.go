package store

import (
	"context"
	"strings"

	"github.com/SaadoGit/ciproxy/internal/wire"
)

// The commit-status outbox (§7.2, R6-2). legs.status_reported holds the last
// status posted for the leg; a leg whose wanted status differs from it is
// pending. The poster calls the vendor after reading, then records what it
// posted with a compare-and-set, so a status is posted at least once and a
// stale poster cannot overwrite a newer report.

// CommitStatus is a commit status state.
type CommitStatus string

const (
	StatusPending CommitStatus = "pending"
	StatusSuccess CommitStatus = "success"
	StatusFailure CommitStatus = "failure"
	StatusError   CommitStatus = "error"
)

// StatusFor is the status a leg in state s reports: success only for passed
// (cached included), failure for failed, error for every other terminal
// state (a canceled leg posts error, §7.2), pending while not terminal.
func StatusFor(s wire.LegState) CommitStatus {
	switch s {
	case wire.LegPassed:
		return StatusSuccess
	case wire.LegFailed:
		return StatusFailure
	case wire.LegErrored, wire.LegCanceled, wire.LegSkipped:
		return StatusError
	}
	return StatusPending
}

// wantedStatus is StatusFor as SQL over l.state.
var wantedStatus = func() string {
	var b strings.Builder
	b.WriteString("CASE l.state")
	for _, s := range []wire.LegState{wire.LegBlocked, wire.LegQueued, wire.LegAssigned, wire.LegRunning,
		wire.LegPassed, wire.LegFailed, wire.LegErrored, wire.LegCanceled, wire.LegSkipped} {
		b.WriteString(" WHEN '" + string(s) + "' THEN '" + string(StatusFor(s)) + "'")
	}
	b.WriteString(" END")
	return b.String()
}()

// PendingStatus is one leg whose commit status must be posted.
type PendingStatus struct {
	Leg    Leg
	Run    Run
	Status CommitStatus // what to post; Leg.StatusReported is what was posted last
}

// PendingStatuses (R6-2) lists the legs of reporting runs (flags.report) whose
// wanted status differs from status_reported, FIFO by (run, leg).
func (db *DB) PendingStatuses(ctx context.Context) ([]PendingStatus, error) {
	return many(ctx, db.read.QueryContext, func(scan func(...any) error) (PendingStatus, error) {
		var l legScan
		var r runScan
		var p PendingStatus
		if err := scan(append(append(l.dest(), r.dest()...), &p.Status)...); err != nil {
			return PendingStatus{}, err
		}
		var err error
		if p.Leg, err = l.value(); err != nil {
			return PendingStatus{}, err
		}
		p.Run, err = r.value()
		return p, err
	}, "SELECT "+prefixed("l.", legCols)+", "+prefixed("r.", runCols)+", "+wantedStatus+
		` FROM legs l JOIN runs r ON r.id = l.run_id
		WHERE json_extract(r.flags_json, '$.report') = 1 AND l.status_reported <> `+wantedStatus+
		` ORDER BY r.id, l.id`)
}

// MarkStatusReported (R6-2). Guard: legs.status_reported still equals from.
// Effects: status_reported = to, version++.
func (db *DB) MarkStatusReported(ctx context.Context, legID string, from, to CommitStatus) error {
	return db.update(ctx, func(t *txn) error {
		var runID string
		if err := t.row(`SELECT COALESCE(MAX(run_id), '') FROM legs WHERE id = ?`, []any{legID}, &runID); err != nil {
			return err
		}
		if err := t.cas(`UPDATE legs SET status_reported = ? WHERE id = ? AND status_reported = ?`,
			string(to), legID, string(from)); err != nil {
			return err
		}
		t.touch(runID)
		return nil
	})
}
