package gitx

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The SCM remote is a local bare repository: real git end to end, no network.

type remoteRig struct {
	t      *testing.T
	ctx    context.Context
	work   string // a developer's clone
	remote string // the SCM remote
	hub    string // the hub's bare repository
}

func newRemoteRig(t *testing.T) *remoteRig {
	r := &remoteRig{t: t, ctx: context.Background(), work: newRepo(t), remote: newBare(t), hub: newBare(t)}
	g(t, r.work, "remote", "add", "origin", r.remote)
	return r
}

// publish pushes the working repository's HEAD to a remote branch.
func (r *remoteRig) publish(branch string) {
	g(r.t, r.work, "push", "-q", "origin", "HEAD:refs/heads/"+branch)
}

// pin gives the hub the commit as a bundle intake would.
func (r *remoteRig) pin(runID, sha string) { send(r.t, r.work, r.hub, runID, sha, nil) }

func (r *remoteRig) fetch() {
	r.t.Helper()
	if err := FetchHeads(r.ctx, r.hub, r.remote, ""); err != nil {
		r.t.Fatalf("FetchHeads: %v", err)
	}
}

func TestRemote_FetchHeadsTracksAndPrunes(t *testing.T) {
	r := newRemoteRig(t)
	c1 := commit(t, r.work, "one", map[string]string{"a.txt": "1\n"})
	r.publish("main")
	r.publish("feature")
	r.fetch()
	if got := refs(t, r.hub, "refs/remotes/origin/"); got != "refs/remotes/origin/feature "+c1+"\nrefs/remotes/origin/main "+c1 {
		t.Fatalf("tracking refs:\n%s", got)
	}
	g(t, r.work, "push", "-q", "origin", ":refs/heads/feature")
	r.fetch()
	if got := refs(t, r.hub, "refs/remotes/origin/"); got != "refs/remotes/origin/main "+c1 {
		t.Fatalf("after prune:\n%s", got)
	}
	if got := refs(t, r.hub, "refs/tags/"); got != "" {
		t.Fatalf("tags fetched: %s", got)
	}
}

func TestRef_ReachabilityIgnoresCiproxyNamespace(t *testing.T) {
	r := newRemoteRig(t)
	base := commit(t, r.work, "base", map[string]string{"a.txt": "1\n"})
	r.publish("main")
	head := commit(t, r.work, "head", map[string]string{"a.txt": "2\n"})
	r.pin("run1", head)
	r.publish("_ciproxy/another-hub-run") // another hub published it under the owned namespace
	r.fetch()

	for sha, want := range map[string]bool{base: true, head: false} {
		if ok, err := Reachable(r.ctx, r.hub, sha); err != nil || ok != want {
			t.Fatalf("Reachable(%s) = %v, %v; want %v", sha[:7], ok, err, want)
		}
	}
	if tip, err := TipBranch(r.ctx, r.hub, head); err != nil || tip != "" {
		t.Fatalf("TipBranch(head) = %q, %v; an owned branch is not a user tip", tip, err)
	}
	if tip, err := TipBranch(r.ctx, r.hub, base); err != nil || tip != "main" {
		t.Fatalf("TipBranch(base) = %q, %v", tip, err)
	}
	u, err := NewObjects(r.ctx, r.hub, head)
	if err != nil || u.Commits != 1 || len(u.Blobs) != 1 {
		t.Fatalf("NewObjects(head) = %+v, %v: an owned branch does not count as published", u, err)
	}
}

func TestRef_PushIsCreateOnly(t *testing.T) {
	r := newRemoteRig(t)
	c1 := commit(t, r.work, "one", map[string]string{"a.txt": "1\n"})
	c2 := commit(t, r.work, "two", map[string]string{"a.txt": "2\n"})
	r.pin("run1", c2)
	ref := OwnedPrefix + "run1"

	if err := PushCreate(r.ctx, r.hub, r.remote, "", c2, ref); err != nil {
		t.Fatalf("PushCreate: %v", err)
	}
	if tip, err := RemoteTip(r.ctx, r.hub, r.remote, "", ref); err != nil || tip != c2 {
		t.Fatalf("RemoteTip = %q, %v", tip, err)
	}
	// Repeating the same push is a success (the lost-reply case lands here).
	if err := PushCreate(r.ctx, r.hub, r.remote, "", c2, ref); err != nil {
		t.Fatalf("repeated PushCreate: %v", err)
	}
	// Someone else's commit at that ref is never overwritten.
	g(t, r.work, "push", "-q", "-f", "origin", c1+":"+ref)
	if err := PushCreate(r.ctx, r.hub, r.remote, "", c2, ref); !errors.Is(err, ErrRefLease) {
		t.Fatalf("PushCreate over another commit = %v, want ErrRefLease", err)
	}
	if got := g(t, r.remote, "rev-parse", ref); got != c1 {
		t.Fatalf("ref moved to %s", got)
	}
	// Only the owned namespace can be written.
	for _, bad := range []string{"refs/heads/main", "refs/heads/_ciproxy/../main", "refs/tags/_ciproxy/x"} {
		if err := PushCreate(r.ctx, r.hub, r.remote, "", c2, bad); err == nil || errors.Is(err, ErrRefLease) {
			t.Fatalf("PushCreate(%s) = %v", bad, err)
		}
		if err := DeleteIfAt(r.ctx, r.hub, r.remote, "", bad, c2); err == nil || errors.Is(err, ErrRefLease) {
			t.Fatalf("DeleteIfAt(%s) = %v", bad, err)
		}
	}
}

func TestRemote_DeleteIfAtIsLeased(t *testing.T) {
	r := newRemoteRig(t)
	c1 := commit(t, r.work, "one", map[string]string{"a.txt": "1\n"})
	c2 := commit(t, r.work, "two", map[string]string{"a.txt": "2\n"})
	r.pin("run1", c2)
	ref := OwnedPrefix + "run1"
	if err := PushCreate(r.ctx, r.hub, r.remote, "", c2, ref); err != nil {
		t.Fatal(err)
	}
	g(t, r.work, "push", "-q", "-f", "origin", c1+":"+ref) // moved by someone else
	if err := DeleteIfAt(r.ctx, r.hub, r.remote, "", ref, c2); !errors.Is(err, ErrRefLease) {
		t.Fatalf("DeleteIfAt a moved ref = %v, want ErrRefLease", err)
	}
	if got := g(t, r.remote, "rev-parse", ref); got != c1 {
		t.Fatalf("moved ref is now %s", got)
	}
	g(t, r.work, "push", "-q", "-f", "origin", c2+":"+ref)
	if err := DeleteIfAt(r.ctx, r.hub, r.remote, "", ref, c2); err != nil {
		t.Fatalf("DeleteIfAt: %v", err)
	}
	if tip, err := RemoteTip(r.ctx, r.hub, r.remote, "", ref); err != nil || tip != "" {
		t.Fatalf("RemoteTip after delete = %q, %v", tip, err)
	}
	if err := DeleteIfAt(r.ctx, r.hub, r.remote, "", ref, c2); !errors.Is(err, ErrRefLease) {
		t.Fatalf("DeleteIfAt an absent ref = %v, want ErrRefLease", err)
	}
}

func TestRemote_RejectedPushIsDefinite(t *testing.T) {
	r := newRemoteRig(t)
	c1 := commit(t, r.work, "one", map[string]string{"a.txt": "1\n"})
	r.pin("run1", c1)
	write(t, r.remote, "hooks/pre-receive", "#!/bin/sh\necho 'refs under _ciproxy are not allowed' >&2\nexit 1\n")
	if err := os.Chmod(filepath.Join(r.remote, "hooks", "pre-receive"), 0o755); err != nil {
		t.Fatal(err)
	}
	err := PushCreate(r.ctx, r.hub, r.remote, "", c1, OwnedPrefix+"run1")
	if !errors.Is(err, ErrRefRejected) {
		t.Fatalf("PushCreate = %v, want ErrRefRejected", err)
	}
	if err := PushCreate(r.ctx, r.hub, "/nonexistent/remote.git", "", c1, OwnedPrefix+"run1"); err == nil ||
		errors.Is(err, ErrRefRejected) || errors.Is(err, ErrRefLease) {
		t.Fatalf("unreachable remote = %v, want an ambiguous error", err)
	}
}

func TestRemote_URLWithCredentialsRefused(t *testing.T) {
	r := newRemoteRig(t)
	if err := FetchHeads(r.ctx, r.hub, "https://user:pass@example.com/example-org/example-app.git", ""); err == nil ||
		strings.Contains(err.Error(), "pass") {
		t.Fatalf("FetchHeads = %v", err)
	}
}

func TestRemote_NewObjectsCountsBlobsAndPaths(t *testing.T) {
	r := newRemoteRig(t)
	commit(t, r.work, "published", map[string]string{"old.txt": "old\n", "dir/keep.txt": "keep\n"})
	r.publish("main")
	commit(t, r.work, "one", map[string]string{"dir/new.txt": "new\n", "dir/keep-copy.txt": "keep\n"})
	head := commit(t, r.work, "two", map[string]string{"top.bin": "\x00\x01\x02", "a.cfg": "same\n", "cfg/.env": "same\n"})
	r.pin("run1", head)
	r.fetch()

	u, err := NewObjects(r.ctx, r.hub, head)
	if err != nil {
		t.Fatal(err)
	}
	var blobs []string
	for _, b := range u.Blobs {
		blobs = append(blobs, b.Path)
	}
	slices.Sort(blobs)
	slices.Sort(u.Paths)
	if u.Commits != 2 || len(blobs) != 3 || u.BlobBytes != 4+3+5 { // one blob for both copies of "same"
		t.Fatalf("unpublished %+v", u)
	}
	if blobs = slices.DeleteFunc(blobs, func(p string) bool { return p == "a.cfg" || p == "cfg/.env" }); !slices.Equal(blobs, []string{"dir/new.txt", "top.bin"}) {
		t.Fatalf("unpublished %+v", u)
	}
	// Paths lists every path of a new blob, and only those: keep-copy.txt reuses
	// a published blob, so it publishes nothing new; the blob at a.cfg and
	// cfg/.env is listed once by rev-list but both paths are here.
	if !slices.Equal(u.Paths, []string{"a.cfg", "cfg/.env", "dir/new.txt", "top.bin"}) {
		t.Fatalf("paths %v", u.Paths)
	}
	var got []string
	err = ReadBlobs(r.ctx, r.hub, u.Blobs, func(b Blob, data []byte) error {
		got = append(got, b.Path+"="+string(data))
		return nil
	})
	slices.Sort(got)
	if err != nil || len(got) != 3 || got[1] != "dir/new.txt=new\n" || got[2] != "top.bin=\x00\x01\x02" {
		t.Fatalf("ReadBlobs = %q, %v", got, err)
	}

	if u, err := NewObjects(r.ctx, r.hub, g(t, r.work, "rev-parse", "HEAD~2")); err != nil || u.Commits != 0 || len(u.Blobs) != 0 {
		t.Fatalf("published commit: %+v, %v", u, err)
	}
}
