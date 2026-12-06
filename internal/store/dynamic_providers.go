package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/SaadoGit/ciproxy/internal/manifest"
)

// DynamicProvider is a dynamically registered worker provider row (R6-8).
// It stores only the SHA-256 hex digest of the worker bearer token, never the
// plaintext token (I8). Because it lives in SQLite, GET /v1/snapshot replicates
// it automatically to warm standby hubs.
type DynamicProvider struct {
	ID        string
	Trust     manifest.TrustLevel
	Priority  int
	TokenHash string          // lowercase 64-char hex sha256(token)
	PowerJSON json.RawMessage // optional JSON-encoded config.Power
	CreatedAt time.Time
}

const dynamicProviderCols = "id, trust, priority, token_hash, power_json, created_at"

func scanDynamicProvider(scan func(...any) error) (DynamicProvider, error) {
	var p DynamicProvider
	var powerStr string
	var created sql.NullInt64
	if err := scan(&p.ID, &p.Trust, &p.Priority, &p.TokenHash, &powerStr, &created); err != nil {
		return DynamicProvider{}, err
	}
	if powerStr != "" {
		p.PowerJSON = json.RawMessage(powerStr)
	}
	p.CreatedAt = fromUnix(created)
	return p, nil
}

// CreateDynamicProvider inserts one dynamic worker provider row. Returns
// ErrStale if a dynamic provider with the same ID or token_hash already exists.
func (db *DB) CreateDynamicProvider(ctx context.Context, p DynamicProvider) error {
	return db.update(ctx, func(t *txn) error {
		var exists int
		if err := t.row(`SELECT COUNT(*) FROM dynamic_providers WHERE id = ? OR token_hash = ?`,
			[]any{p.ID, p.TokenHash}, &exists); err != nil {
			return err
		}
		if exists > 0 {
			return ErrStale
		}
		_, err := t.exec(`INSERT INTO dynamic_providers (`+dynamicProviderCols+`) VALUES (?, ?, ?, ?, ?, ?)`,
			p.ID, string(p.Trust), p.Priority, p.TokenHash, string(p.PowerJSON), p.CreatedAt.Unix())
		return err
	})
}

// GetDynamicProvider reads one dynamic provider by ID, or ErrNotFound.
func (db *DB) GetDynamicProvider(ctx context.Context, id string) (DynamicProvider, error) {
	return one(ctx, db.read.QueryContext, scanDynamicProvider,
		`SELECT `+dynamicProviderCols+` FROM dynamic_providers WHERE id = ?`, id)
}

// ListDynamicProviders returns every dynamic provider ordered by creation time
// then ID.
func (db *DB) ListDynamicProviders(ctx context.Context) ([]DynamicProvider, error) {
	return many(ctx, db.read.QueryContext, scanDynamicProvider,
		`SELECT `+dynamicProviderCols+` FROM dynamic_providers ORDER BY created_at, id`)
}

// DeleteDynamicProvider removes a dynamic provider row and its ephemeral
// worker/health rows in one transaction. Returns ErrNotFound if id is not a
// dynamic provider, or ErrStale if id still has live attempts.
func (db *DB) DeleteDynamicProvider(ctx context.Context, id string) error {
	return db.update(ctx, func(t *txn) error {
		var found int
		if err := t.row(`SELECT COUNT(*) FROM dynamic_providers WHERE id = ?`, []any{id}, &found); err != nil {
			return err
		}
		if found == 0 {
			return ErrNotFound
		}
		var live int
		if err := t.row(`SELECT COUNT(*) FROM attempts WHERE provider_id = ? AND state IN `+liveStates,
			[]any{id}, &live); err != nil {
			return err
		}
		if live > 0 {
			return ErrStale
		}
		if _, err := t.exec(`DELETE FROM dynamic_providers WHERE id = ?`, id); err != nil {
			return err
		}
		if _, err := t.exec(`DELETE FROM workers WHERE provider_id = ?`, id); err != nil {
			return err
		}
		if _, err := t.exec(`DELETE FROM provider_health WHERE provider_id = ?`, id); err != nil {
			return err
		}
		return nil
	})
}
