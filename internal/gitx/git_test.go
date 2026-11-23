package gitx

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// setup pins git's identity and config for every helper and every gitx call in a test.
func setup(t *testing.T) {
	t.Helper()
	for k, v := range map[string]string{
		"GIT_AUTHOR_NAME": "ciproxy", "GIT_AUTHOR_EMAIL": "dev@example.com",
		"GIT_COMMITTER_NAME": "ciproxy", "GIT_COMMITTER_EMAIL": "dev@example.com",
		"GIT_AUTHOR_DATE": "2020-01-01T00:00:00Z", "GIT_COMMITTER_DATE": "2020-01-01T00:00:00Z",
		"GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": os.DevNull,
	} {
		t.Setenv(k, v)
	}
}

// g runs real git in dir and returns trimmed stdout; a failure fails the test.
func g(t *testing.T, dir string, args ...string) string {
	t.Helper()
	c := exec.Command("git", args...)
	c.Dir = dir
	out, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// newRepo makes a working repository on branch main.
func newRepo(t *testing.T) string {
	t.Helper()
	setup(t)
	dir := t.TempDir()
	g(t, dir, "init", "-q", "-b", "main")
	return dir
}

func newBare(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "hub.git")
	g(t, t.TempDir(), "init", "-q", "--bare", dir)
	return dir
}

// write creates or replaces a file (slash-separated name) without committing it.
func write(t *testing.T, dir, name, content string) {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// commit writes the files, stages everything and commits; it returns the new commit id.
func commit(t *testing.T, dir, msg string, files map[string]string) string {
	t.Helper()
	for name, content := range files {
		write(t, dir, name, content)
	}
	g(t, dir, "add", "-A")
	g(t, dir, "commit", "-q", "-m", msg)
	return g(t, dir, "rev-parse", "HEAD")
}

// refs lists the refs of a repository under a prefix.
func refs(t *testing.T, dir, prefix string) string {
	t.Helper()
	return g(t, dir, "for-each-ref", "--format=%(refname) %(objectname)", prefix)
}

func TestShow_ReadsFileFromCommit(t *testing.T) {
	repo := newRepo(t)
	c1 := commit(t, repo, "one", map[string]string{".ciproxy.yaml": "version: 1\n", "src/a.go": "package a\n"})
	write(t, repo, ".ciproxy.yaml", "version: 2\n") // working tree differs from the commit

	got, err := Show(context.Background(), repo, c1, ".ciproxy.yaml")
	if err != nil || string(got) != "version: 1\n" {
		t.Fatalf("Show = %q, %v", got, err)
	}
	if got, err = Show(context.Background(), repo, c1, "src/a.go"); err != nil || string(got) != "package a\n" {
		t.Fatalf("Show nested = %q, %v", got, err)
	}
	if _, err = Show(context.Background(), repo, c1, "missing.yaml"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Show missing: want fs.ErrNotExist, got %v", err)
	}
}

func TestResolveCommitAndIsDirty(t *testing.T) {
	ctx := context.Background()
	repo := newRepo(t)
	c1 := commit(t, repo, "one", map[string]string{"a.txt": "a\n", ".gitignore": "*.log\n"})

	if got, err := ResolveCommit(ctx, repo, "HEAD"); err != nil || got != c1 {
		t.Fatalf("ResolveCommit(HEAD) = %q, %v; want %s", got, err, c1)
	}
	if _, err := ResolveCommit(ctx, repo, "no-such-branch"); err == nil {
		t.Fatal("ResolveCommit of an unknown revision must fail")
	}
	if _, err := ResolveCommit(ctx, repo, "--help"); err == nil {
		t.Fatal("ResolveCommit must refuse an option-looking revision")
	}

	dirty := func() bool {
		t.Helper()
		d, err := IsDirty(ctx, repo)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	if dirty() {
		t.Fatal("clean tree reported dirty")
	}
	write(t, repo, "debug.log", "ignored\n")
	if dirty() {
		t.Fatal("an ignored file must not make the tree dirty")
	}
	write(t, repo, "new.txt", "untracked\n")
	if !dirty() {
		t.Fatal("untracked file must make the tree dirty")
	}
	if err := os.Remove(filepath.Join(repo, "new.txt")); err != nil {
		t.Fatal(err)
	}
	write(t, repo, "a.txt", "changed\n")
	if !dirty() {
		t.Fatal("modified tracked file must make the tree dirty")
	}
}
