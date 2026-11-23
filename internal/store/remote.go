package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// Remote refs (§5.4, R6-2): runs.remote_json records what the source task
// learned about a run's commit on the SCM remote, and remote_refs records the
// hub-owned branches it created, the only refs the hub may delete (I7).
//
// remote_refs life cycle:
//
//	intent ──MarkRefPushed──▶ pushed ──BeginRefDelete──▶ deleting ──MarkRefDeleted──▶ deleted
//	   └───────────────────────┴──────MarkRefMoved──────────┴──▶ moved
//
// moved means the hub stops managing the ref: the remote does not hold it at
// the recorded commit (another commit, or absent after a refused push), so
// the hub never pushes or deletes it again.

// RemoteFacts is runs.remote_json. The zero value ({}) means the source task
// has not run for this run yet.
type RemoteFacts struct {
	Reachable bool   `json:"reachable,omitempty"`  // a user branch on the remote contains the commit
	Tip       string `json:"tip,omitempty"`        // a user branch whose tip is the commit
	Owned     string `json:"owned,omitempty"`      // the hub-owned branch pushed for this run
	PushBlock string `json:"push_block,omitempty"` // why no hub-owned branch can exist for this run
}

// RemoteFactsOf decodes runs.remote_json; a malformed blob reads as unchecked.
func RemoteFactsOf(r Run) RemoteFacts {
	var f RemoteFacts
	if json.Unmarshal(r.RemoteJSON, &f) != nil {
		return RemoteFacts{}
	}
	return f
}

// RecordRemote (§5.4, R6-2). Guard: run active. Effects: runs.remote_json =
// facts (the whole object; the caller merges), version++.
func (db *DB) RecordRemote(ctx context.Context, runID string, facts RemoteFacts) error {
	b, err := json.Marshal(facts)
	if err != nil {
		return fmt.Errorf("store: remote facts: %w", err)
	}
	return db.update(ctx, func(t *txn) error {
		if err := t.cas(`UPDATE runs SET remote_json = ? WHERE id = ? AND state = 'active'`, string(b), runID); err != nil {
			return err
		}
		t.touch(runID)
		return nil
	})
}

// InsertRefIntent (§5.4 Push, R6-2): the intent row, committed before any
// push. Guard: the run has no remote_refs row and is active. ref is the full
// ref name (refs/heads/_ciproxy/<run-id>), sha the commit it will hold.
func (db *DB) InsertRefIntent(ctx context.Context, runID, ref, sha string, now time.Time) error {
	return db.update(ctx, func(t *txn) error {
		n, err := t.exec(`INSERT INTO remote_refs (run_id, ref, sha, state, created_at)
			SELECT id, ?, ?, 'intent', ? FROM runs WHERE id = ? AND state = 'active'
			AND NOT EXISTS (SELECT 1 FROM remote_refs WHERE run_id = ?)`, ref, sha, unix0(now), runID, runID)
		if err != nil {
			return err
		}
		if n == 0 {
			return ErrStale
		}
		return nil
	})
}

// MarkRefPushed (R6-2). Guard: row intent. Effects: pushed.
func (db *DB) MarkRefPushed(ctx context.Context, runID string) error {
	return db.refCAS(ctx, `UPDATE remote_refs SET state = 'pushed' WHERE run_id = ? AND state = 'intent'`, runID)
}

// MarkRefMoved (R6-2, I7). Guard: row intent, pushed or deleting. Effects:
// moved; the hub never touches the ref again.
func (db *DB) MarkRefMoved(ctx context.Context, runID string) error {
	return db.refCAS(ctx, `UPDATE remote_refs SET state = 'moved'
		WHERE run_id = ? AND state IN ('intent','pushed','deleting')`, runID)
}

// BeginRefDelete (§5.4 Delete, R6-2). Guard: row pushed; the run terminal;
// every attempt of the run physically terminal (none dispatching or running);
// and its artifacts finalized: no passed or failed attempt still has
// artifacts_state unset (the hub fetches before it finalizes, so such a row
// would be output not yet collected). Effects: deleting. now is not stored:
// deleted_at is set by MarkRefDeleted.
func (db *DB) BeginRefDelete(ctx context.Context, runID string, now time.Time) error {
	_ = now
	return db.refCAS(ctx, `UPDATE remote_refs SET state = 'deleting' WHERE run_id = ? AND state = 'pushed'
		AND EXISTS (SELECT 1 FROM runs r WHERE r.id = remote_refs.run_id AND r.state <> 'active')
		AND NOT EXISTS (SELECT 1 FROM attempts a JOIN legs l ON l.id = a.leg_id
			WHERE l.run_id = remote_refs.run_id AND (a.state IN `+liveStates+`
			OR (a.state IN ('passed','failed') AND a.artifacts_state = '')))`, runID)
}

// MarkRefDeleted (R6-2). Guard: row deleting. Effects: deleted, deleted_at = now.
func (db *DB) MarkRefDeleted(ctx context.Context, runID string, now time.Time) error {
	return db.refCAS(ctx, `UPDATE remote_refs SET state = 'deleted', deleted_at = ?
		WHERE run_id = ? AND state = 'deleting'`, now.Unix(), runID)
}

// refCAS runs one guarded remote_refs update. remote_refs is not part of the
// run view, so the run version does not move.
func (db *DB) refCAS(ctx context.Context, q string, args ...any) error {
	return db.update(ctx, func(t *txn) error { return t.cas(q, args...) })
}

const refCols = "run_id, ref, sha, state, created_at, deleted_at"

func scanRef(scan func(...any) error) (RemoteRef, error) {
	var r RemoteRef
	var created, deleted sql.NullInt64
	if err := scan(&r.RunID, &r.Ref, &r.SHA, &r.State, &created, &deleted); err != nil {
		return RemoteRef{}, err
	}
	r.CreatedAt, r.DeletedAt = fromUnix(created), fromUnix(deleted)
	return r, nil
}

// RemoteRef returns the run's remote_refs row, or ErrNotFound.
func (db *DB) RemoteRef(ctx context.Context, runID string) (RemoteRef, error) {
	return one(ctx, db.read.QueryContext, scanRef, "SELECT "+refCols+" FROM remote_refs WHERE run_id = ?", runID)
}

// RemoteRefsIn returns the remote_refs rows in any of the given states, by
// run ID: the janitor's whole view of the remote (§5.4: owned rows only).
func (db *DB) RemoteRefsIn(ctx context.Context, states ...RemoteRefState) ([]RemoteRef, error) {
	if len(states) == 0 {
		return nil, nil
	}
	args := make([]any, len(states))
	for i, s := range states {
		args[i] = string(s)
	}
	return many(ctx, db.read.QueryContext, scanRef, "SELECT "+refCols+" FROM remote_refs WHERE state IN (?"+
		strings.Repeat(",?", len(states)-1)+") ORDER BY run_id", args...)
}
