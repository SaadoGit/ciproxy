package store

import (
	"context"
	"database/sql"
	_ "embed"
	"fmt"
)

//go:embed schema.sql
var schemaSQL string

// schemaVersion is the PRAGMA user_version that schema.sql produces.
const schemaVersion = 3

// migrate1to2 adds the run registry texts (R6-3). ADD COLUMN appends, so a
// migrated runs table has the same columns, in the same order, as a fresh one.
const migrate1to2 = `
ALTER TABLE runs ADD COLUMN title TEXT NOT NULL DEFAULT '';
ALTER TABLE runs ADD COLUMN description TEXT NOT NULL DEFAULT '';
ALTER TABLE runs ADD COLUMN client TEXT NOT NULL DEFAULT '';`

// migrate2to3 adds worker docker_only capability (R6-7) and backpressure
// reject_reason (R6-6) to the workers table.
const migrate2to3 = `
ALTER TABLE workers ADD COLUMN docker_only INTEGER NOT NULL DEFAULT 0;
ALTER TABLE workers ADD COLUMN reject_reason TEXT NOT NULL DEFAULT '';`

// migrate brings the database to schemaVersion in one transaction: a fresh
// database (user_version 0) gets schema.sql, a version-1 database gets
// migrate1to2 + migrate2to3, a version-2 database gets migrate2to3. A database
// already at schemaVersion is left alone; a newer one is refused. No migration
// framework (W-M1): each schema version adds one case here.
func migrate(ctx context.Context, write *sql.DB) error {
	tx, err := write.BeginTx(ctx, nil) // IMMEDIATE: a concurrent opener waits, then sees the new version
	if err != nil {
		return fmt.Errorf("store: migrate: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var v int
	if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v); err != nil {
		return fmt.Errorf("store: migrate: read user_version: %w", err)
	}
	var step string
	switch v {
	case schemaVersion:
		return nil
	case 0:
		step = schemaSQL
	case 1:
		step = migrate1to2 + "\n" + migrate2to3
	case 2:
		step = migrate2to3
	default:
		return fmt.Errorf("store: database schema version %d is newer than this binary's %d", v, schemaVersion)
	}
	if _, err := tx.ExecContext(ctx, step); err != nil {
		return fmt.Errorf("store: migrate from version %d: %w", v, err)
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", schemaVersion)); err != nil {
		return fmt.Errorf("store: migrate: set user_version: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: migrate: commit: %w", err)
	}
	return nil
}
