package gitx

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
)

func snapshot(t *testing.T, repo string) string {
	t.Helper()
	sha, err := Snapshot(context.Background(), repo)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	return sha
}

func TestSnapshot_LeavesBranchAndIndexUntouched(t *testing.T) {
	repo := newRepo(t)
	head := commit(t, repo, "one", map[string]string{"a.txt": "a\n", "b.txt": "b\n", ".gitignore": "*.log\n"})
	write(t, repo, "a.txt", "a staged\n")
	g(t, repo, "add", "a.txt")
	write(t, repo, "b.txt", "b unstaged\n")
	write(t, repo, "untracked.txt", "u\n")
	write(t, repo, "ignored.log", "x\n")
	_ = g(t, repo, "status", "--porcelain") // settle the index before measuring it

	indexPath := filepath.Join(repo, ".git", "index")
	indexBefore, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	statusBefore := g(t, repo, "status", "--porcelain")
	refsBefore := g(t, repo, "for-each-ref")
	branchBefore := g(t, repo, "symbolic-ref", "HEAD")

	snap := snapshot(t, repo)

	indexAfter, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(indexBefore, indexAfter) {
		t.Error("the real index changed")
	}
	if got := g(t, repo, "status", "--porcelain"); got != statusBefore {
		t.Errorf("status changed:\nbefore %q\nafter  %q", statusBefore, got)
	}
	if got := g(t, repo, "for-each-ref"); got != refsBefore {
		t.Errorf("refs changed:\nbefore %q\nafter  %q", refsBefore, got)
	}
	if got := g(t, repo, "symbolic-ref", "HEAD"); got != branchBefore {
		t.Errorf("HEAD moved from %s to %s", branchBefore, got)
	}
	if got := g(t, repo, "rev-parse", "HEAD"); got != head {
		t.Errorf("branch tip moved from %s to %s", head, got)
	}
	if got := g(t, repo, "rev-parse", snap+"^"); got != head {
		t.Errorf("snapshot parent = %s, want HEAD %s", got, head)
	}
	if got := g(t, repo, "show", snap+":untracked.txt"); got != "u" {
		t.Errorf("untracked file missing from the snapshot: %q", got)
	}
	if out := g(t, repo, "ls-tree", "-r", "--name-only", snap); out != ".gitignore\na.txt\nb.txt\nuntracked.txt" {
		t.Errorf("snapshot tree = %q (ignored.log must be absent)", out)
	}
}

func TestSnapshot_StagedThenUnstagedUsesWorkingTree(t *testing.T) {
	repo := newRepo(t)
	commit(t, repo, "one", map[string]string{"a.txt": "a\n", "gone.txt": "g\n"})
	write(t, repo, "a.txt", "a staged\n")
	write(t, repo, "staged-new.txt", "staged new\n")
	g(t, repo, "add", "a.txt", "staged-new.txt")
	write(t, repo, "a.txt", "a working tree\n")                              // changed again after staging
	if err := os.Remove(filepath.Join(repo, "staged-new.txt")); err != nil { // staged, then deleted
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(repo, "gone.txt")); err != nil { // tracked, deleted
		t.Fatal(err)
	}

	snap := snapshot(t, repo)
	if got := g(t, repo, "show", snap+":a.txt"); got != "a working tree" {
		t.Errorf("a.txt = %q, want the working-tree content", got)
	}
	if out := g(t, repo, "ls-tree", "-r", "--name-only", snap); out != "a.txt" {
		t.Errorf("snapshot tree = %q, want only a.txt", out)
	}
}

func TestSnapshot_TrackedFileMatchingIgnoreIncluded(t *testing.T) {
	repo := newRepo(t)
	commit(t, repo, "one", map[string]string{".gitignore": "*.log\n", "a.txt": "a\n"})
	write(t, repo, "kept.log", "v1\n")
	g(t, repo, "add", "-f", "kept.log")
	g(t, repo, "commit", "-q", "-m", "track an ignored-pattern file")

	write(t, repo, "kept.log", "v2 modified\n")
	write(t, repo, "other.log", "untracked and ignored\n")

	snap := snapshot(t, repo)
	if got := g(t, repo, "show", snap+":kept.log"); got != "v2 modified" {
		t.Errorf("tracked file matching .gitignore = %q, want its modified content", got)
	}
	if out := g(t, repo, "ls-tree", "-r", "--name-only", snap); out != ".gitignore\na.txt\nkept.log" {
		t.Errorf("snapshot tree = %q (other.log is untracked and ignored)", out)
	}
}

func TestSnapshot_SameTreeSameSHA(t *testing.T) {
	repo := newRepo(t)
	commit(t, repo, "one", map[string]string{"a.txt": "a\n"})
	write(t, repo, "a.txt", "dirty\n")
	write(t, repo, "new.txt", "new\n")

	s1 := snapshot(t, repo)
	s2 := snapshot(t, repo)
	if s1 != s2 {
		t.Fatalf("unchanged dirty tree gave %s then %s", s1, s2)
	}
	write(t, repo, "new.txt", "changed\n")
	if s3 := snapshot(t, repo); s3 == s1 {
		t.Fatal("a changed tree must give a different SHA")
	}
	// Staging the very same content changes nothing about the snapshot.
	write(t, repo, "new.txt", "new\n")
	g(t, repo, "add", "new.txt")
	if s4 := snapshot(t, repo); s4 != s1 {
		t.Fatalf("staging identical content changed the snapshot: %s vs %s", s4, s1)
	}
}

// The user's working tree is read with the user's global git config: a file
// their global excludesFile ignores is neither dirty nor in the snapshot, just
// as `git status` shows it.
func TestSnapshot_HonoursUserGlobalConfig(t *testing.T) {
	repo := newRepo(t)
	head := commit(t, repo, "one", map[string]string{"a.txt": "a\n"})
	cfgDir := t.TempDir()
	excludes := filepath.Join(cfgDir, "excludes")
	if err := os.WriteFile(excludes, []byte("*.tmp\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	global := filepath.Join(cfgDir, "gitconfig")
	cfg := "[core]\n\texcludesFile = " + filepath.ToSlash(excludes) + "\n"
	if err := os.WriteFile(global, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	write(t, repo, "scratch.tmp", "local only\n")

	if got := g(t, repo, "status", "--porcelain"); got != "" {
		t.Fatalf("precondition: git status should be clean, got %q", got)
	}
	dirty, err := IsDirty(context.Background(), repo)
	if err != nil || dirty {
		t.Fatalf("IsDirty = %v, %v; want false like git status", dirty, err)
	}
	snap := snapshot(t, repo)
	if got, want := g(t, repo, "rev-parse", snap+"^{tree}"), g(t, repo, "rev-parse", head+"^{tree}"); got != want {
		t.Fatalf("snapshot tree %s carries the globally ignored file; want HEAD's tree %s", got, want)
	}
}
