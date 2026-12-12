package gitx

import (
	"context"
	"errors"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var testNow = time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

// bigContent is incompressible, so a bundle that carries it is clearly larger than one that does not.
func bigContent() string {
	b := make([]byte, 300<<10)
	rand.New(rand.NewSource(1)).Read(b)
	return string(b)
}

func fileSize(t *testing.T, path string) int64 {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Size()
}

// send creates a bundle of commit (excluding have), pins it on hub for runID and
// confirms it, as one successful submit would.
func send(t *testing.T, repo, hub, runID, commit string, have []string) {
	t.Helper()
	ctx := context.Background()
	b, err := CreateBundle(ctx, repo, commit, have, testNow)
	if err != nil {
		t.Fatalf("CreateBundle: %v", err)
	}
	defer b.Close()
	if err := VerifyAndPin(ctx, hub, b.Path, runID, commit); err != nil {
		t.Fatalf("VerifyAndPin: %v", err)
	}
	if err := b.Confirm(ctx); err != nil {
		t.Fatalf("Confirm: %v", err)
	}
}

func TestBundle_IncrementalSmallerThanFull(t *testing.T) {
	ctx := context.Background()
	repo, hub := newRepo(t), newBare(t)
	c1 := commit(t, repo, "big", map[string]string{"blob.bin": bigContent()})
	send(t, repo, hub, "run1", c1, nil)
	c2 := commit(t, repo, "small", map[string]string{"note.txt": "hello\n"})

	have, err := HaveTips(ctx, hub)
	if err != nil || len(have) != 1 || have[0] != c1 {
		t.Fatalf("HaveTips = %v, %v; want [%s]", have, err, c1)
	}
	b, err := CreateBundle(ctx, repo, c2, have, testNow)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	incremental := fileSize(t, b.Path)
	if err := VerifyAndPin(ctx, hub, b.Path, "run2", c2); err != nil {
		t.Fatalf("an incremental bundle must pin on a hub that has its prerequisites: %v", err)
	}
	if err := b.Full(ctx); err != nil {
		t.Fatal(err)
	}
	full := fileSize(t, b.Path)
	if incremental*5 >= full {
		t.Errorf("incremental bundle (%d bytes) should be far smaller than full (%d bytes)", incremental, full)
	}
}

func TestBundle_RoundTripUnpushedCommit(t *testing.T) {
	ctx := context.Background()
	repo, hub := newRepo(t), newBare(t)
	mirror := filepath.Join(t.TempDir(), "work", "repos", "example-app.git") // does not exist yet
	c1 := commit(t, repo, "unpushed", map[string]string{".ciproxy.yaml": "version: 1\n"})
	// The repository has no remote at all: the commit exists only here.

	send(t, repo, hub, "run1", c1, nil)
	if !Pinned(ctx, hub, "run1", c1) {
		t.Fatal("run1 must be pinned on the hub")
	}
	if Pinned(ctx, hub, "run2", c1) || Pinned(ctx, hub, "run1", c1[:39]+"0") {
		t.Fatal("Pinned must be exact about run and commit")
	}
	if got, err := Show(ctx, hub, c1, ".ciproxy.yaml"); err != nil || string(got) != "version: 1\n" {
		t.Fatalf("hub cannot read the manifest from the pinned commit: %q, %v", got, err)
	}

	lease, err := LeaseBundle(ctx, hub, "run1", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(lease)
	if err := FetchBundle(ctx, mirror, lease); err != nil {
		t.Fatalf("FetchBundle into a missing mirror: %v", err)
	}
	if got, err := ResolveCommit(ctx, mirror, c1); err != nil || got != c1 {
		t.Fatalf("worker mirror lacks the commit: %q, %v", got, err)
	}
	if got, err := Show(ctx, mirror, c1, ".ciproxy.yaml"); err != nil || string(got) != "version: 1\n" {
		t.Fatalf("worker mirror content: %q, %v", got, err)
	}
	if tips, _ := HaveTips(ctx, mirror); len(tips) != 1 || tips[0] != c1 {
		t.Fatalf("mirror tips = %v, want [%s]", tips, c1)
	}
}

func TestBundle_LeavesNoRefBehind(t *testing.T) {
	ctx := context.Background()
	repo, hub := newRepo(t), newBare(t)
	mirror := filepath.Join(t.TempDir(), "mirror.git")
	c1 := commit(t, repo, "one", map[string]string{"a.txt": "a\n"})

	b, err := CreateBundle(ctx, repo, c1, nil, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if refs(t, repo, txPrefix) == "" {
		t.Fatal("the tx ref must anchor the commit until the hub confirms")
	}
	if err := VerifyAndPin(ctx, hub, b.Path, "run1", c1); err != nil {
		t.Fatal(err)
	}
	if err := b.Confirm(ctx); err != nil {
		t.Fatal(err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	if err := b.Close(); err != nil {
		t.Fatalf("Close twice: %v", err)
	}
	if _, err := os.Stat(b.Path); !os.IsNotExist(err) {
		t.Fatalf("bundle file must be gone: %v", err)
	}
	lease, err := LeaseBundle(ctx, hub, "run1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := FetchBundle(ctx, mirror, lease); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(lease)

	for name, dir := range map[string]string{"client": repo, "hub": hub, "worker": mirror} {
		if got := refs(t, dir, txPrefix); got != "" {
			t.Errorf("%s keeps tx refs: %s", name, got)
		}
		if got := refs(t, dir, incomingPrefix); got != "" {
			t.Errorf("%s keeps incoming refs: %s", name, got)
		}
	}
	if got := refs(t, repo, "refs/ciproxy/"); got != "" {
		t.Errorf("client keeps ciproxy refs: %s", got)
	}
}

func TestBundle_WrongSHARejected(t *testing.T) {
	ctx := context.Background()
	repo, hub := newRepo(t), newBare(t)
	a := commit(t, repo, "a", map[string]string{"a.txt": "a\n"})
	bad := commit(t, repo, "b", map[string]string{"b.txt": "b\n"})

	// The run expects commit a, but the client uploads a bundle of commit b.
	b, err := CreateBundle(ctx, repo, bad, nil, testNow)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if err := VerifyAndPin(ctx, hub, b.Path, "run1", a); !errors.Is(err, ErrWrongCommit) {
		t.Fatalf("want ErrWrongCommit, got %v", err)
	}
	if Pinned(ctx, hub, "run1", a) || Pinned(ctx, hub, "run1", bad) {
		t.Error("a rejected bundle must not be pinned")
	}
	if got := refs(t, hub, "refs/ciproxy/"); got != "" {
		t.Errorf("a rejected bundle leaves refs: %s", got)
	}
	if _, err := ResolveCommit(ctx, hub, bad); err == nil {
		t.Error("the wrong commit must not enter the hub repository")
	}
	if err := VerifyAndPin(ctx, hub, b.Path, "run1", "not-a-sha"); err == nil {
		t.Error("a malformed commit id must be refused")
	}
	if err := VerifyAndPin(ctx, hub, b.Path, "../escape", a); err == nil {
		t.Error("a run id that is not a safe ref name must be refused")
	}
}

func TestBundle_MissingPrereqFallsBackToFullOnce(t *testing.T) {
	ctx := context.Background()
	repo, hub := newRepo(t), newBare(t) // the hub is empty
	c1 := commit(t, repo, "one", map[string]string{"a.txt": "a\n"})
	c2 := commit(t, repo, "two", map[string]string{"b.txt": "b\n"})

	// The client believes the hub has c1 (a stale `have`): the incremental bundle cannot apply.
	b, err := CreateBundle(ctx, repo, c2, []string{c1, "0123456789012345678901234567890123456789"}, testNow)
	if err != nil {
		t.Fatalf("a have the client lacks must be ignored: %v", err)
	}
	defer b.Close()
	if err := VerifyAndPin(ctx, hub, b.Path, "run1", c2); !errors.Is(err, ErrNeedFull) {
		t.Fatalf("want ErrNeedFull, got %v", err)
	}
	if Pinned(ctx, hub, "run1", c2) || refs(t, hub, "refs/ciproxy/") != "" {
		t.Fatal("ErrNeedFull must leave nothing pinned or half-fetched")
	}

	if err := b.Full(ctx); err != nil {
		t.Fatal(err)
	}
	if err := VerifyAndPin(ctx, hub, b.Path, "run1", c2); err != nil {
		t.Fatalf("the full bundle must succeed: %v", err)
	}
	if !Pinned(ctx, hub, "run1", c2) {
		t.Fatal("run1 must be pinned after the full retry")
	}
	if err := b.Confirm(ctx); err != nil {
		t.Fatal(err)
	}
	if got := refs(t, repo, txPrefix); got != "" {
		t.Errorf("tx ref left after confirm: %s", got)
	}
}

func TestBundle_CommitAlreadyInHaveYieldsFullBundle(t *testing.T) {
	ctx := context.Background()
	repo, hub, other := newRepo(t), newBare(t), newBare(t)
	commit(t, repo, "one", map[string]string{"a.txt": "a\n"})
	c2 := commit(t, repo, "two", map[string]string{"b.txt": "b\n"})
	send(t, repo, hub, "run1", c2, nil)

	// git refuses an empty bundle; the fallback must still produce a usable one.
	b, err := CreateBundle(ctx, repo, c2, []string{c2}, testNow)
	if err != nil {
		t.Fatalf("CreateBundle with the commit in have: %v", err)
	}
	defer b.Close()
	if err := VerifyAndPin(ctx, other, b.Path, "run1", c2); err != nil {
		t.Fatalf("the fallback bundle must be complete: %v", err)
	}
}

func TestPinIfPresent(t *testing.T) {
	ctx := context.Background()
	repo, hub := newRepo(t), newBare(t)
	c1 := commit(t, repo, "one", map[string]string{"a.txt": "a\n"})
	send(t, repo, hub, "run1", c1, nil)

	if ok, err := PinIfPresent(ctx, hub, "run2", c1); err != nil || !ok || !Pinned(ctx, hub, "run2", c1) {
		t.Fatalf("a commit the hub holds is pinned without a bundle: ok=%v err=%v", ok, err)
	}
	if ok, err := PinIfPresent(ctx, hub, "run3", "0123456789012345678901234567890123456789"); err != nil || ok {
		t.Fatalf("an absent commit is not pinned: ok=%v err=%v", ok, err)
	}
	if tips, _ := HaveTips(ctx, hub); len(tips) != 1 {
		t.Fatalf("two runs on one commit are one tip, got %v", tips)
	}
	if tips, err := HaveTips(ctx, filepath.Join(t.TempDir(), "missing.git")); err != nil || tips != nil {
		t.Fatalf("a missing repository has no tips: %v, %v", tips, err)
	}
}

func TestLeaseBundle_IncrementalForWorker(t *testing.T) {
	ctx := context.Background()
	repo, hub := newRepo(t), newBare(t)
	worker := filepath.Join(t.TempDir(), "w1.git")
	fresh := filepath.Join(t.TempDir(), "w2.git")
	c1 := commit(t, repo, "big", map[string]string{"blob.bin": bigContent()})
	c2 := commit(t, repo, "small", map[string]string{"note.txt": "hello\n"})
	send(t, repo, hub, "run1", c1, nil)
	send(t, repo, hub, "run2", c2, nil)

	lease := func(runID string, have []string) string {
		t.Helper()
		p, err := LeaseBundle(ctx, hub, runID, have)
		if err != nil {
			t.Fatalf("LeaseBundle(%s): %v", runID, err)
		}
		t.Cleanup(func() { os.Remove(p) })
		return p
	}
	if err := FetchBundle(ctx, worker, lease("run1", nil)); err != nil {
		t.Fatal(err)
	}
	have, _ := HaveTips(ctx, worker)
	inc, full := lease("run2", have), lease("run2", nil)
	if fileSize(t, inc)*5 >= fileSize(t, full) {
		t.Errorf("incremental lease (%d) should be far smaller than full (%d)", fileSize(t, inc), fileSize(t, full))
	}
	if err := FetchBundle(ctx, fresh, inc); !errors.Is(err, ErrNeedFull) {
		t.Fatalf("an incremental lease on an empty mirror must be ErrNeedFull, got %v", err)
	}
	if err := FetchBundle(ctx, worker, inc); err != nil {
		t.Fatal(err)
	}
	if got, err := ResolveCommit(ctx, worker, c2); err != nil || got != c2 {
		t.Fatalf("worker lacks c2: %q, %v", got, err)
	}
	// A later run at the same commit still needs its own pin in the mirror.
	if ok, err := PinIfPresent(ctx, hub, "run3", c2); err != nil || !ok {
		t.Fatalf("pin repeat: %v, %v", ok, err)
	}
	have, err := HaveTips(ctx, worker)
	if err != nil {
		t.Fatal(err)
	}
	repeat := lease("run3", have)
	t.Logf("full %d bytes, exact match %d bytes", fileSize(t, full), fileSize(t, repeat))
	if fileSize(t, repeat) > 512 {
		t.Fatal("an exact match should carry only the header and an empty pack")
	}
	if err := FetchBundle(ctx, worker, repeat); err != nil || !Pinned(ctx, worker, "run3", c2) {
		t.Fatalf("warm mirror did not receive the new pin: %v", err)
	}
	// A stale have must fail verification, then succeed on the worker's full retry.
	if err := FetchBundle(ctx, fresh, repeat); !errors.Is(err, ErrNeedFull) {
		t.Fatalf("stale mirror: want ErrNeedFull, got %v", err)
	}
	if err := FetchBundle(ctx, fresh, lease("run3", nil)); err != nil || !Pinned(ctx, fresh, "run3", c2) {
		t.Fatalf("full retry failed: %v", err)
	}
	for _, tips := range [][]string{nil, have} {
		if _, err := LeaseBundle(ctx, hub, "run9", tips); err == nil {
			t.Fatal("a lease for an unpinned run must fail")
		}
	}
}

func TestSweepTxRefs_DeletesOnlyOldRefs(t *testing.T) {
	ctx := context.Background()
	repo := newRepo(t)
	c1 := commit(t, repo, "one", map[string]string{"a.txt": "a\n"})
	mk := func(age time.Duration) string {
		t.Helper()
		b, err := CreateBundle(ctx, repo, c1, nil, testNow.Add(-age))
		if err != nil {
			t.Fatal(err)
		}
		_ = b.Close()
		return b.ref
	}
	old, edge, fresh := mk(2*time.Hour), mk(59*time.Minute), mk(0)
	g(t, repo, "update-ref", txPrefix+"unparsable", c1)

	if err := SweepTxRefs(ctx, repo, testNow); err != nil {
		t.Fatal(err)
	}
	left := refs(t, repo, txPrefix)
	for _, want := range []string{edge, fresh, txPrefix + "unparsable"} {
		if !strings.Contains(left, want) {
			t.Errorf("sweep removed %s", want)
		}
	}
	if strings.Contains(left, old) {
		t.Errorf("sweep kept the 2h-old ref %s", old)
	}
	if err := SweepTxRefs(ctx, repo, testNow); err != nil {
		t.Fatalf("a second sweep with nothing to do: %v", err)
	}
}
