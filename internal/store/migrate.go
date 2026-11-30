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
const schemaVersion = 6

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

// migrate3to4 adds the dynamic_providers table for live worker onboarding (R6-8).
const migrate3to4 = `
CREATE TABLE dynamic_providers (
  id TEXT PRIMARY KEY,
  trust TEXT NOT NULL CHECK (trust IN ('hosted-ci','private-vm','local')),
  priority INTEGER NOT NULL DEFAULT 0,
  token_hash TEXT NOT NULL UNIQUE,
  power_json TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL);`

// migrate4to5 adds the administrative disabled flag to provider_health so a
// provider can stop taking new jobs without removing its registration or service.
const migrate4to5 = `
ALTER TABLE provider_health ADD COLUMN disabled INTEGER NOT NULL DEFAULT 0;`

// migrate5to6 adds the platform of a worker's Docker daemon when it is not
// the host's (R6-9): a Windows worker running Linux containers.
const migrate5to6 = `
ALTER TABLE workers ADD COLUMN container_platform TEXT NOT NULL DEFAULT '';`

// migrate brings the database to schemaVersion in one transaction: a fresh
// database (user_version 0) gets schema.sql, earlier versions step through
// their additive DDL migrations. A database already at schemaVersion is left
// alone; a newer one is refused. No migration framework (W-M1).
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
		step = migrate1to2 + "\n" + migrate2to3 + "\n" + migrate3to4 + "\n" + migrate4to5 + "\n" + migrate5to6
	case 2:
		step = migrate2to3 + "\n" + migrate3to4 + "\n" + migrate4to5 + "\n" + migrate5to6
	case 3:
		step = migrate3to4 + "\n" + migrate4to5 + "\n" + migrate5to6
	case 4:
		step = migrate4to5 + "\n" + migrate5to6
	case 5:
		step = migrate5to6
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
