package store

import (
	"testing"
)

func TestStore_Migrate_AppliesSchemaOnceAndSetsUserVersion(t *testing.T) {
	db, path := openTemp(t)
	ctx := testCtx(t)
	var v, tables int
	ok(t, db.read.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v))
	ok(t, db.read.QueryRowContext(ctx, "SELECT COUNT(*) FROM sqlite_master WHERE type = 'table'").Scan(&tables))
	if v != schemaVersion || tables != 8 {
		t.Fatalf("fresh database: user_version %d, %d tables; want %d and 8", v, tables, schemaVersion)
	}
	submit(t, db, runSpec("r1", job("a")))
	ok(t, db.Close())

	// Reopening does not re-apply the schema (CREATE TABLE would fail) and keeps the data.
	db2, err := Open(path)
	ok(t, err)
	if d := getRun(t, db2, "r1"); len(d.Legs) != 1 {
		t.Fatalf("after reopen: %+v", d)
	}
	ok(t, db2.Close())
}

func TestStore_Migrate_RefusesNewerSchema(t *testing.T) {
	db, path := openTemp(t)
	_, err := db.write.ExecContext(testCtx(t), "PRAGMA user_version = 99")
	ok(t, err)
	ok(t, db.Close())
	if db2, err := Open(path); err == nil {
		_ = db2.Close()
		t.Fatal("Open accepted a database from a newer binary")
	}
}
