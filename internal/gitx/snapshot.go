package gitx

import (
	"context"
	"os"
	"path/filepath"
)

// snapshotIdent is the fixed author and committer of snapshot commits, so the
// same tree on the same HEAD always yields the same commit id.
var snapshotIdent = []string{
	"GIT_AUTHOR_NAME=ciproxy", "GIT_AUTHOR_EMAIL=ciproxy@example.com",
	"GIT_COMMITTER_NAME=ciproxy", "GIT_COMMITTER_EMAIL=ciproxy@example.com",
}

// Snapshot builds a commit of HEAD overlaid with the working tree: tracked
// changes and untracked, non-ignored files (DESIGN §5.3 step 1). It uses a
// temporary index seeded from HEAD, so the real index, the branch and every
// existing ref are neither read nor written. The same tree on the same HEAD
// yields the same SHA: identity and dates are fixed (HEAD's committer date).
func Snapshot(ctx context.Context, repoDir string) (string, error) {
	tmp, err := os.MkdirTemp("", "ciproxy-snap-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)

	head, err := ResolveCommit(ctx, repoDir, "HEAD")
	if err != nil {
		return "", err
	}
	when, err := in(repoDir).out(ctx, "show", "-s", "--format=%ct", head)
	if err != nil {
		return "", err
	}
	date := when + " +0000"

	// The user's config applies: `add -A` must see their excludes and line-ending
	// rules exactly as `git status` does.
	idx := runner{dir: repoDir, env: []string{"GIT_INDEX_FILE=" + filepath.Join(tmp, "index")}, userConfig: true}
	if _, err := idx.git(ctx, "read-tree", head); err != nil {
		return "", err
	}
	if _, err := idx.git(ctx, "add", "-A"); err != nil {
		return "", err
	}
	tree, err := idx.out(ctx, "write-tree")
	if err != nil {
		return "", err
	}
	commit := runner{dir: repoDir, env: append([]string{"GIT_AUTHOR_DATE=" + date, "GIT_COMMITTER_DATE=" + date}, snapshotIdent...)}
	return commit.out(ctx, "-c", "commit.gpgsign=false", "commit-tree", tree, "-p", head, "-m", "ciproxy snapshot")
}
