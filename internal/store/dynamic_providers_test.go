package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/SaadoGit/ciproxy/internal/manifest"
	"github.com/SaadoGit/ciproxy/internal/wire"
)

func TestStore_DynamicProviders_CRUDAndLiveAttemptGuard(t *testing.T) {
	db, _ := openTemp(t)
	ctx := testCtx(t)

	p1 := DynamicProvider{
		ID:        "hz-1",
		Trust:     manifest.TrustPrivateVM,
		Priority:  95,
		TokenHash: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		PowerJSON: json.RawMessage(`{"driver":"hetzner","mode":"ephemeral"}`),
		CreatedAt: t0,
	}
	ok(t, db.CreateDynamicProvider(ctx, p1))

	// Duplicate ID or token_hash fails with ErrStale.
	if err := db.CreateDynamicProvider(ctx, p1); !errors.Is(err, ErrStale) {
		t.Fatalf("duplicate create = %v, want ErrStale", err)
	}
	dupTok := p1
	dupTok.ID = "hz-2"
	if err := db.CreateDynamicProvider(ctx, dupTok); !errors.Is(err, ErrStale) {
		t.Fatalf("duplicate token_hash = %v, want ErrStale", err)
	}

	got, err := db.GetDynamicProvider(ctx, "hz-1")
	ok(t, err)
	if got.ID != p1.ID || got.Trust != p1.Trust || got.Priority != p1.Priority || got.TokenHash != p1.TokenHash || string(got.PowerJSON) != string(p1.PowerJSON) {
		t.Fatalf("GetDynamicProvider = %+v, want %+v", got, p1)
	}

	p2 := DynamicProvider{
		ID:        "vps-2",
		Trust:     manifest.TrustLocal,
		Priority:  80,
		TokenHash: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		CreatedAt: at(10),
	}
	ok(t, db.CreateDynamicProvider(ctx, p2))
	list, err := db.ListDynamicProviders(ctx)
	ok(t, err)
	if len(list) != 2 || list[0].ID != "hz-1" || list[1].ID != "vps-2" {
		t.Fatalf("ListDynamicProviders = %+v", list)
	}

	// Register a worker row and a live attempt on hz-1; deletion must be refused.
	_, err = db.WorkerHello(ctx, Hello{
		ProviderID: "hz-1", BootID: "b1", Version: "v0.2",
		Caps: wire.WorkerCaps{OS: "linux", Arch: "amd64", Docker: true, DockerOnly: true, Slots: 2},
		Load: wire.WorkerLoad{Accepting: true}, Now: at(15),
	})
	ok(t, err)
	submit(t, db, runSpec("r1", job("build")))
	d := getRun(t, db, "r1")
	_, err = db.ClaimLeg(ctx, Claim{LegID: d.Legs[0].ID, AttemptID: "a1", ProviderID: "hz-1", Platform: "linux/amd64", Capacity: 2, Now: at(16)})
	ok(t, err)
	if err := db.DeleteDynamicProvider(ctx, "hz-1"); !errors.Is(err, ErrStale) {
		t.Fatalf("delete with live attempt = %v, want ErrStale", err)
	}

	// Once finalized, delete succeeds and removes workers row too.
	zero := 0
	ok(t, db.FinalizeAttempt(ctx, Finalize{AttemptID: "a1", State: wire.AttemptPassed, ExitCode: &zero, Now: at(20)}))
	ok(t, db.DeleteDynamicProvider(ctx, "hz-1"))
	if _, err := db.GetDynamicProvider(ctx, "hz-1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after delete: GetDynamicProvider = %v, want ErrNotFound", err)
	}
	if _, err := db.GetWorker(ctx, "hz-1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after delete: GetWorker = %v, want ErrNotFound", err)
	}
	if err := db.DeleteDynamicProvider(ctx, "unknown"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delete unknown = %v, want ErrNotFound", err)
	}
}

func TestStore_Migrate_Version3To4_AddsDynamicProvidersAndSnapshotsCleanly(t *testing.T) {
	ctx := testCtx(t)
	path := filepath.Join(t.TempDir(), "hub-v3.db")
	raw, err := sql.Open("sqlite", path)
	ok(t, err)
	_, err = raw.ExecContext(ctx, v1Schema+"\n"+migrate1to2+"\n"+migrate2to3+"\nPRAGMA user_version = 3;")
	ok(t, err)
	ok(t, raw.Close())

	db, err := Open(path)
	ok(t, err)
	defer func() { _ = db.Close() }()

	fresh, _ := openTemp(t)
	if got, want := tableInfo(t, ctx, db.read, "dynamic_providers"), tableInfo(t, ctx, fresh.read, "dynamic_providers"); !reflect.DeepEqual(got, want) {
		t.Fatalf("dynamic_providers schema mismatch:\n got %v\nwant %v", got, want)
	}

	ok(t, db.CreateDynamicProvider(ctx, DynamicProvider{
		ID: "snap-w1", Trust: manifest.TrustPrivateVM, Priority: 90,
		TokenHash: "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc",
		CreatedAt: t0,
	}))
	snapPath := filepath.Join(t.TempDir(), "snap.db")
	ok(t, db.Snapshot(ctx, snapPath))
	snapDB, err := Open(snapPath)
	ok(t, err)
	defer func() { _ = snapDB.Close() }()
	list, err := snapDB.ListDynamicProviders(ctx)
	ok(t, err)
	if len(list) != 1 || list[0].ID != "snap-w1" {
		t.Fatalf("snapshot dynamic providers = %+v", list)
	}
}
