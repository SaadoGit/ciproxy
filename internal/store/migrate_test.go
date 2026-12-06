package store

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/SaadoGit/ciproxy/internal/wire"
)

func TestStore_Migrate_AppliesSchemaOnceAndSetsUserVersion(t *testing.T) {
	db, path := openTemp(t)
	ctx := testCtx(t)
	var v, tables int
	ok(t, db.read.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v))
	ok(t, db.read.QueryRowContext(ctx, "SELECT COUNT(*) FROM sqlite_master WHERE type = 'table'").Scan(&tables))
	if v != schemaVersion || tables != 9 {
		t.Fatalf("fresh database: user_version %d, %d tables; want %d and 9", v, tables, schemaVersion)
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

// v1Schema is the v0.1 schema, frozen: the database a v0.1 hub left behind.
//
//go:embed testdata/schema_v1.sql
var v1Schema string

// dumpRows reads every row of every table, keyed by table, in rowid order.
func dumpRows(t *testing.T, ctx context.Context, q *sql.DB) map[string][][]any {
	t.Helper()
	tables := map[string][][]any{}
	rows, err := q.QueryContext(ctx, "SELECT name FROM sqlite_master WHERE type = 'table' ORDER BY name")
	ok(t, err)
	var names []string
	for rows.Next() {
		var n string
		ok(t, rows.Scan(&n))
		names = append(names, n)
	}
	ok(t, rows.Err())
	_ = rows.Close()
	for _, tbl := range names {
		rows, err := q.QueryContext(ctx, "SELECT * FROM "+tbl+" ORDER BY rowid")
		ok(t, err)
		cols, err := rows.Columns()
		ok(t, err)
		tables[tbl] = [][]any{}
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			ok(t, rows.Scan(ptrs...))
			tables[tbl] = append(tables[tbl], vals)
		}
		ok(t, rows.Err())
		_ = rows.Close()
	}
	return tables
}

func tableInfo(t *testing.T, ctx context.Context, q *sql.DB, tbl string) [][]any {
	t.Helper()
	rows, err := q.QueryContext(ctx, "SELECT name, type, \"notnull\", dflt_value, pk FROM pragma_table_info(?) ORDER BY cid", tbl)
	ok(t, err)
	defer func() { _ = rows.Close() }()
	var out [][]any
	for rows.Next() {
		var name, typ string
		var notNull, pk int64
		var dflt sql.NullString
		ok(t, rows.Scan(&name, &typ, &notNull, &dflt, &pk))
		out = append(out, []any{name, typ, notNull, dflt.String, pk})
	}
	ok(t, rows.Err())
	return out
}

// writeV1Database builds, with the frozen v0.1 schema and no store code, a
// version-1 database holding a finished run, a superseded run, an active run
// with a leg and an attempt, a cache entry and a remote ref.
func writeV1Database(t *testing.T, ctx context.Context, path string) {
	t.Helper()
	raw, err := sql.Open("sqlite", path)
	ok(t, err)
	defer func() { ok(t, raw.Close()) }()
	jobJSON, err := json.Marshal(job("a"))
	ok(t, err)
	_, err = raw.ExecContext(ctx, v1Schema+"\nPRAGMA user_version = 1;")
	ok(t, err)
	stmts := []struct {
		q    string
		args []any
	}{
		{`INSERT INTO runs (id, submission_id, project, target, branch, commit_sha, tree_sha, source_state, state,
			flags_json, remote_json, version, created_at, finished_at)
			VALUES ('r1', 'sub-r1', 'example-app', 'full', 'main', 'c0ffee-r1', 'tree-r1', 'ready', 'passed',
			'{"no_cache":true}', '{"reachable":true}', 7, ?, ?)`, []any{unix0(t0), unix0(at(60))}},
		{`INSERT INTO runs (id, submission_id, project, target, branch, commit_sha, source_state, state,
			cancel_reason, superseded_by, error, version, created_at, finished_at)
			VALUES ('r2', 'sub-r2', 'example-app', 'full', 'feature', 'c0ffee-r2', 'pending', 'canceled',
			'superseded', NULL, '', 3, ?, ?)`, []any{unix0(at(10)), unix0(at(20))}},
		{`INSERT INTO runs (id, submission_id, project, target, branch, commit_sha, tree_sha, source_state, state,
			version, created_at) VALUES ('r3', 'sub-r3', 'example-app', 'full', 'feature', 'c0ffee-r3', 'tree-r3',
			'ready', 'active', 2, ?)`, []any{unix0(at(20))}},
		{`UPDATE runs SET superseded_by = 'r3' WHERE id = 'r2'`, nil},
		{`INSERT INTO legs (id, run_id, job, job_json, input_hash, cacheable, state, attempt_id, runnable_at)
			VALUES ('r3-a', 'r3', 'a', ?, 'hash-a', 1, 'running', 'att1', ?)`, []any{string(jobJSON), unix0(at(20))}},
		{`INSERT INTO attempts (id, leg_id, seq, provider_id, platform, state, external_id, created_at, started_at)
			VALUES ('att1', 'r3-a', 1, 'gha', 'linux/amd64', 'running', 'ext-1', ?, ?)`, []any{unix0(at(21)), unix0(at(22))}},
		{`INSERT INTO cache_entries (project, job, input_hash, attempt_id, provider_id, commit_sha, created_at, expires_at)
			VALUES ('example-app', 'a', 'hash-a', 'att0', 'gha', 'c0ffee-r1', ?, ?)`, []any{unix0(at(60)), unix0(at(86400))}},
		{`INSERT INTO remote_refs (run_id, ref, sha, state, created_at) VALUES ('r3', 'refs/heads/_ciproxy/r3', 'c0ffee-r3', 'pushed', ?)`,
			[]any{unix0(at(20))}},
	}
	for _, s := range stmts {
		_, err := raw.ExecContext(ctx, s.q, s.args...)
		ok(t, err)
	}
}

func TestStore_Migrate_Version1To2_KeepsEveryRowAndAddsEmptyTexts(t *testing.T) {
	ctx := testCtx(t)
	path := filepath.Join(t.TempDir(), "hub.db")
	writeV1Database(t, ctx, path)
	raw, err := sql.Open("sqlite", path)
	ok(t, err)
	v1Rows := dumpRows(t, ctx, raw)
	ok(t, raw.Close())
	if len(v1Rows["runs"]) != 3 || len(v1Rows["legs"]) != 1 || len(v1Rows["attempts"]) != 1 {
		t.Fatalf("fixture: %d runs, %d legs, %d attempts", len(v1Rows["runs"]), len(v1Rows["legs"]), len(v1Rows["attempts"]))
	}

	db, err := Open(path)
	ok(t, err)
	var v int
	ok(t, db.read.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v))
	if v != schemaVersion {
		t.Fatalf("user_version after migration = %d, want %d", v, schemaVersion)
	}

	// Every row of every table survives; each run gains three empty texts,
	// and dynamic_providers starts empty.
	want := map[string][][]any{"dynamic_providers": {}}
	for tbl, rows := range v1Rows {
		want[tbl] = rows
		if tbl == "runs" {
			want[tbl] = nil
			for _, r := range rows {
				want[tbl] = append(want[tbl], append(append([]any{}, r...), "", "", ""))
			}
		}
	}
	migrated := dumpRows(t, ctx, db.read)
	if !reflect.DeepEqual(migrated, want) {
		t.Fatalf("rows after migration:\n got %v\nwant %v", migrated, want)
	}

	// The migrated runs, workers, and provider_health tables match a fresh database column for column.
	fresh, _ := openTemp(t)
	for _, tbl := range []string{"runs", "workers", "provider_health"} {
		if got, w := tableInfo(t, ctx, db.read, tbl), tableInfo(t, ctx, fresh.read, tbl); !reflect.DeepEqual(got, w) {
			t.Fatalf("migrated %s columns differ from a fresh database:\n got %v\nwant %v", tbl, got, w)
		}
	}

	// The store reads the old rows and writes the new columns.
	d := getRun(t, db, "r3")
	if d.Run.Title != "" || d.Run.Description != "" || d.Run.Client != "" || len(d.Legs) != 1 || len(d.Attempts) != 1 {
		t.Fatalf("migrated r3 = %+v", d)
	}
	if r := getRun(t, db, "r2").Run; r.SupersededBy != "r3" || r.CancelReason != wire.CancelSuperseded {
		t.Fatalf("migrated r2 = %+v", r)
	}
	in := runSpec("r4")
	in.Title, in.Description, in.Client = "after migration", "line one\nline two", "laptop"
	if r := submit(t, db, in); r.Title != in.Title || r.Description != in.Description || r.Client != in.Client {
		t.Fatalf("run submitted after migration = %+v", r)
	}
	before := dumpRows(t, ctx, db.read)
	ok(t, db.Close())

	// A database at schemaVersion opened again is left alone.
	db2, err := Open(path)
	ok(t, err)
	defer func() { _ = db2.Close() }()
	ok(t, db2.read.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v))
	if after := dumpRows(t, ctx, db2.read); v != schemaVersion || !reflect.DeepEqual(after, before) {
		t.Fatalf("reopen changed the database: user_version %d\nbefore %v\nafter  %v", v, before, after)
	}
}

func TestStore_Migrate_Version2To3_PreservesWorkersAndPersistsDockerOnlyAndReason(t *testing.T) {
	ctx := testCtx(t)
	path := filepath.Join(t.TempDir(), "hub-v2.db")
	raw, err := sql.Open("sqlite", path)
	ok(t, err)
	_, err = raw.ExecContext(ctx, v1Schema+"\n"+migrate1to2+"\nPRAGMA user_version = 2;")
	ok(t, err)
	_, err = raw.ExecContext(ctx, `INSERT INTO workers (provider_id, boot_id, session_epoch, version, os, arch, docker, tags_json, slots, accepting, cpu, mem_free_mb, disk_free_mb, last_seen_at)
		VALUES ('w1', 'boot-1', 1, 'v0.1', 'linux', 'amd64', 1, '["fast"]', 2, 1, 0.25, 4096, 10240, ?)`, unix0(t0))
	ok(t, err)
	ok(t, raw.Close())

	db, err := Open(path)
	ok(t, err)
	defer func() { _ = db.Close() }()

	w, err := db.GetWorker(ctx, "w1")
	ok(t, err)
	if w.Caps.DockerOnly || w.Load.Reason != "" || !w.Caps.Docker || w.Caps.Slots != 2 {
		t.Fatalf("migrated worker = %+v", w)
	}
	err = db.RecordWorkerSync(ctx, WorkerSync{
		ProviderID: "w1", Epoch: 1, Version: "v0.2",
		Caps: wire.WorkerCaps{OS: "linux", Arch: "amd64", Docker: true, DockerOnly: true, Slots: 2},
		Load: wire.WorkerLoad{CPU: 0.1, MemFreeMB: 4096, DiskFreeMB: 512, Accepting: false, Reason: "disk low"},
		Now:  at(10),
	})
	ok(t, err)
	w2, err := db.GetWorker(ctx, "w1")
	ok(t, err)
	if !w2.Caps.DockerOnly || w2.Load.Reason != "disk low" || w2.Load.Accepting {
		t.Fatalf("synced worker = %+v, want DockerOnly=true Reason=disk low", w2)
	}
}

func TestStore_Migrate_Version4To5_PreservesHealthAndPersistsDisabled(t *testing.T) {
	ctx := testCtx(t)
	path := filepath.Join(t.TempDir(), "hub-v4.db")
	raw, err := sql.Open("sqlite", path)
	ok(t, err)
	_, err = raw.ExecContext(ctx, v1Schema+"\n"+migrate1to2+"\n"+migrate2to3+"\n"+migrate3to4+"\nPRAGMA user_version = 4;")
	ok(t, err)
	_, err = raw.ExecContext(ctx, `INSERT INTO provider_health (provider_id, healthy, last_ok_at, status_json)
		VALUES ('p1', 1, ?, '{"platforms":[]}')`, unix0(t0))
	ok(t, err)
	ok(t, raw.Close())

	db, err := Open(path)
	ok(t, err)
	defer func() { _ = db.Close() }()

	find := func(id string) ProviderHealth {
		rows, err := db.ProviderHealthRows(ctx)
		ok(t, err)
		for _, r := range rows {
			if r.ProviderID == id {
				return r
			}
		}
		t.Fatalf("provider_health row %q not found", id)
		return ProviderHealth{}
	}

	if h := find("p1"); !h.Healthy || h.Disabled {
		t.Fatalf("migrated p1 = %+v, want Healthy=true Disabled=false", h)
	}
	ok(t, db.SetProviderDisabled(ctx, "p1", true))
	if h := find("p1"); !h.Disabled || !h.Healthy {
		t.Fatalf("after disable p1 = %+v, want Disabled=true Healthy=true", h)
	}
	// Health updates must never clobber the administrative disabled flag.
	ok(t, db.RecordProbe(ctx, "p1", json.RawMessage(`{"platforms":[]}`), at(10)))
	ok(t, db.RecordProviderSuccess(ctx, "p1", at(20)))
	_, err = db.RecordProviderFailure(ctx, ProviderFailure{ProviderID: "p1", Class: wire.ErrClassTransient, Msg: "boom", Now: at(30)})
	ok(t, err)
	ok(t, db.SeedProviderStatus(ctx, "p1", json.RawMessage(`{"platforms":[]}`)))
	if h := find("p1"); !h.Disabled {
		t.Fatalf("health updates clobbered Disabled on p1: %+v", h)
	}

	ok(t, db.SetProviderDisabled(ctx, "p1", false))
	if h := find("p1"); h.Disabled {
		t.Fatalf("after re-enable p1 = %+v, want Disabled=false", h)
	}
	// Works for a provider that did not yet have a provider_health row.
	ok(t, db.SetProviderDisabled(ctx, "p2", true))
	if h := find("p2"); !h.Disabled || !h.Healthy {
		t.Fatalf("new row p2 = %+v, want Disabled=true Healthy=true", h)
	}
}

func TestStore_Migrate_Version5To6_PreservesWorkersAndPersistsContainerPlatform(t *testing.T) {
	ctx := testCtx(t)
	path := filepath.Join(t.TempDir(), "hub-v5.db")
	raw, err := sql.Open("sqlite", path)
	ok(t, err)
	_, err = raw.ExecContext(ctx, v1Schema+"\n"+migrate1to2+"\n"+migrate2to3+"\n"+migrate3to4+"\n"+migrate4to5+"\nPRAGMA user_version = 5;")
	ok(t, err)
	_, err = raw.ExecContext(ctx, `INSERT INTO workers (provider_id, boot_id, session_epoch, version, os, arch, docker, tags_json, slots, accepting, cpu, mem_free_mb, disk_free_mb, last_seen_at, docker_only, reject_reason)
		VALUES ('w1', 'boot-1', 1, 'v0.2', 'windows', 'amd64', 1, '[]', 2, 1, 0.25, 4096, 10240, ?, 0, '')`, unix0(t0))
	ok(t, err)
	ok(t, raw.Close())

	db, err := Open(path)
	ok(t, err)
	defer func() { _ = db.Close() }()
	fresh, _ := openTemp(t)
	if got, w := tableInfo(t, ctx, db.read, "workers"), tableInfo(t, ctx, fresh.read, "workers"); !reflect.DeepEqual(got, w) {
		t.Fatalf("migrated workers columns differ from a fresh database:\n got %v\nwant %v", got, w)
	}
	w, err := db.GetWorker(ctx, "w1")
	ok(t, err)
	if w.Caps.ContainerPlatform != "" || w.Caps.OS != "windows" || !w.Caps.Docker || w.Caps.Slots != 2 {
		t.Fatalf("migrated worker = %+v", w)
	}
	caps := wire.WorkerCaps{OS: "windows", Arch: "amd64", Docker: true, ContainerPlatform: "linux/amd64", Slots: 2}
	ok(t, db.RecordWorkerSync(ctx, WorkerSync{ProviderID: "w1", Epoch: 1, Version: "v0.2", Caps: caps,
		Load: wire.WorkerLoad{Accepting: true}, Now: at(10)}))
	if w, err = db.GetWorker(ctx, "w1"); err != nil || w.Caps.ContainerPlatform != "linux/amd64" {
		t.Fatalf("synced worker = %+v, %v; want container_platform linux/amd64", w, err)
	}
	caps.ContainerPlatform = ""
	_, err = db.WorkerHello(ctx, Hello{ProviderID: "w1", BootID: "boot-2", Caps: caps, Now: at(20)})
	ok(t, err)
	if w, err = db.GetWorker(ctx, "w1"); err != nil || w.Caps.ContainerPlatform != "" {
		t.Fatalf("worker after a hello without a daemon platform = %+v, %v; want it cleared", w, err)
	}
}
