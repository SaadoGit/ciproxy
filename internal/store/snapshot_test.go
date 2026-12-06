package store_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/SaadoGit/ciproxy/internal/store"
	"github.com/SaadoGit/ciproxy/internal/wire"
)

func TestSnapshotProducesConsistentCopy(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "live.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	now := time.Date(2026, 11, 25, 20, 0, 0, 0, time.UTC)
	if _, err := db.WorkerHello(ctx, store.Hello{
		ProviderID: "vm-1",
		BootID:     "boot-1",
		Version:    "v0.2.0",
		Caps:       wire.WorkerCaps{OS: "linux", Arch: "arm64", Slots: 4},
		Load:       wire.WorkerLoad{Accepting: true},
		Now:        now,
	}); err != nil {
		t.Fatalf("WorkerHello: %v", err)
	}

	snapPath := filepath.Join(dir, "snapshot.db")
	if err := db.Snapshot(ctx, snapPath); err != nil {
		t.Fatalf("Snapshot: %v", err)
	}

	// Open the snapshot independently (no -wal/-shm copied) and verify data matches.
	snapDB, err := store.Open(snapPath)
	if err != nil {
		t.Fatalf("Open snapshot: %v", err)
	}
	defer snapDB.Close()

	w, err := snapDB.GetWorker(ctx, "vm-1")
	if err != nil {
		t.Fatalf("GetWorker from snapshot: %v", err)
	}
	if w.BootID != "boot-1" || w.Caps.Slots != 4 {
		t.Fatalf("snapshot worker = %+v, want boot-1 / 4 slots", w)
	}
}
