// Package store owns the hub's SQLite database. It is the only package that
// imports database/sql.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	_ "modernc.org/sqlite" // pure-Go driver, registers "sqlite"
)

// connQuery carries the pragmas of DESIGN §2.3 in the DSN, so the driver
// applies them to every new connection it opens, not only the first.
const connQuery = "_pragma=journal_mode(WAL)" +
	"&_pragma=foreign_keys(1)" +
	"&_pragma=busy_timeout(5000)" +
	"&_pragma=synchronous(NORMAL)"

// DB is the hub's database: one writer handle and one read pool.
type DB struct {
	write *sql.DB // MaxOpenConns = 1; transactions begin IMMEDIATE
	read  *sql.DB // read pool
}

// Open opens (creating it if needed) the database file at path.
func Open(path string) (*DB, error) {
	// modernc splits the DSN at the first '?', and for a name that does not
	// start with "file:" hands the part before it to SQLite as a plain
	// filename. So a plain path plus "?query" is correct on every OS, Windows
	// backslashes and drive letters included, with no URI escaping to get
	// wrong. A path that would break that split is refused instead.
	if path == "" || strings.ContainsRune(path, '?') || strings.HasPrefix(path, "file:") {
		return nil, fmt.Errorf("store: unusable database path %q", path)
	}

	write, err := sql.Open("sqlite", path+"?_txlock=immediate&"+connQuery)
	if err != nil {
		return nil, fmt.Errorf("store: open writer: %w", err)
	}
	write.SetMaxOpenConns(1)

	read, err := sql.Open("sqlite", path+"?"+connQuery)
	if err != nil {
		_ = write.Close()
		return nil, fmt.Errorf("store: open reader: %w", err)
	}

	db := &DB{write: write, read: read}
	// sql.Open is lazy: ping so a bad path fails here. The writer goes first
	// because it creates the file and switches it to WAL.
	if err := write.PingContext(context.Background()); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("store: ping writer: %w", err)
	}
	if err := read.PingContext(context.Background()); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("store: ping reader: %w", err)
	}
	if err := migrate(context.Background(), write); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

// Close closes both handles.
func (db *DB) Close() error {
	return errors.Join(db.write.Close(), db.read.Close())
}

// Snapshot writes a transactionally consistent, standalone SQLite copy of the
// database to dstPath using VACUUM INTO (R6-5). dstPath must not exist yet.
func (db *DB) Snapshot(ctx context.Context, dstPath string) error {
	if dstPath == "" {
		return errors.New("store: snapshot path is required")
	}
	if _, err := db.write.ExecContext(ctx, "VACUUM INTO ?", dstPath); err != nil {
		return fmt.Errorf("store: snapshot: %w", err)
	}
	return nil
}
