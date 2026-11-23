package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"modernc.org/sqlite"
)

// sqliteBusy is SQLITE_BUSY, the primary result code.
const sqliteBusy = 5

func testCtx(t *testing.T) context.Context {
	t.Helper()
	// A bound, not a sleep: generous so a loaded machine is not a failure.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func openTemp(t *testing.T) (*DB, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "hub.db")
	db, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db, path
}

func pragmaString(t *testing.T, ctx context.Context, c *sql.Conn, name string) string {
	t.Helper()
	var v string
	if err := c.QueryRowContext(ctx, "PRAGMA "+name).Scan(&v); err != nil {
		t.Fatalf("PRAGMA %s: %v", name, err)
	}
	return v
}

func assertPragmas(t *testing.T, ctx context.Context, label string, c *sql.Conn) {
	t.Helper()
	want := map[string]string{
		"journal_mode": "wal",
		"foreign_keys": "1",
		"busy_timeout": "5000",
		"synchronous":  "1", // NORMAL
	}
	for name, w := range want {
		if got := pragmaString(t, ctx, c, name); got != w {
			t.Errorf("%s: PRAGMA %s = %q, want %q", label, name, got, w)
		}
	}
}

func TestStore_PragmasOnEveryConnection(t *testing.T) {
	ctx := testCtx(t)
	db, path := openTemp(t)

	w, err := db.write.Conn(ctx)
	if err != nil {
		t.Fatalf("writer conn: %v", err)
	}
	assertPragmas(t, ctx, "writer", w)
	_ = w.Close()

	// Hold two reader connections at once so the pool must open a second one.
	r1, err := db.read.Conn(ctx)
	if err != nil {
		t.Fatalf("reader conn 1: %v", err)
	}
	defer r1.Close()
	r2, err := db.read.Conn(ctx)
	if err != nil {
		t.Fatalf("reader conn 2: %v", err)
	}
	defer r2.Close()
	assertPragmas(t, ctx, "reader 1", r1)
	assertPragmas(t, ctx, "reader 2", r2)
	if st := db.read.Stats(); st.OpenConnections < 2 {
		t.Fatalf("read pool has %d open connections, want at least 2", st.OpenConnections)
	}

	// A fresh process view of the same file: reopen and check again.
	_ = r1.Close()
	_ = r2.Close()
	if err := db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	db2, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer db2.Close()
	for label, h := range map[string]*sql.DB{"reopened writer": db2.write, "reopened reader": db2.read} {
		c, err := h.Conn(ctx)
		if err != nil {
			t.Fatalf("%s conn: %v", label, err)
		}
		assertPragmas(t, ctx, label, c)
		_ = c.Close()
	}
}

func TestOpen_RoundTripsRow(t *testing.T) {
	ctx := testCtx(t)
	db, path := openTemp(t)

	if _, err := db.write.ExecContext(ctx, "CREATE TABLE kv (k TEXT PRIMARY KEY, v TEXT NOT NULL)"); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := db.write.ExecContext(ctx, "INSERT INTO kv (k, v) VALUES (?, ?)", "alpha", "one"); err != nil {
		t.Fatalf("insert: %v", err)
	}
	read := func(h *DB) {
		t.Helper()
		var v string
		if err := h.read.QueryRowContext(ctx, "SELECT v FROM kv WHERE k = ?", "alpha").Scan(&v); err != nil {
			t.Fatalf("select: %v", err)
		}
		if v != "one" {
			t.Fatalf("v = %q, want %q", v, "one")
		}
	}
	read(db)

	if err := db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	db2, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer db2.Close()
	read(db2)
}

func TestOpen_WriterTxIsImmediate(t *testing.T) {
	ctx := testCtx(t)
	db, path := openTemp(t)

	tx, err := db.write.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer tx.Rollback() // nothing executed inside: only BEGIN IMMEDIATE holds the lock

	// Independent connection that fails at once instead of waiting.
	other, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(0)")
	if err != nil {
		t.Fatalf("open other: %v", err)
	}
	defer other.Close()
	c, err := other.Conn(ctx)
	if err != nil {
		t.Fatalf("other conn: %v", err)
	}
	defer c.Close()

	start := time.Now()
	_, err = c.ExecContext(ctx, "BEGIN IMMEDIATE")
	if err == nil {
		_, _ = c.ExecContext(ctx, "ROLLBACK")
		t.Fatal("BEGIN IMMEDIATE succeeded while the writer transaction was open")
	}
	var se *sqlite.Error
	if !errors.As(err, &se) || se.Code()&0xff != sqliteBusy {
		t.Fatalf("err = %v, want SQLITE_BUSY", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("BEGIN IMMEDIATE took %v to fail, want immediate", d)
	}
}

func TestOpen_FailsOnMissingDirectory(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "no-such-dir", "hub.db"))
	if err == nil {
		_ = db.Close()
		t.Fatal("Open succeeded on a path whose directory does not exist")
	}
}

func TestOpen_RejectsPathThatBreaksDSN(t *testing.T) {
	for _, p := range []string{"", "a?b.db", "file:hub.db"} {
		if db, err := Open(p); err == nil {
			_ = db.Close()
			t.Errorf("Open(%q) succeeded, want error", p)
		}
	}
}
