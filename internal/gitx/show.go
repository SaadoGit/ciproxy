package gitx

import (
	"context"
	"fmt"
	"io/fs"
	"strings"
)

// Show returns the content of the file at path (slash-separated, relative to
// the repository root) in a commit, e.g. `.ciproxy.yaml`. A path absent from
// the commit yields an error that satisfies errors.Is(err, fs.ErrNotExist).
func Show(ctx context.Context, repoDir, commit, path string) ([]byte, error) {
	if err := checkSHA(commit); err != nil {
		return nil, err
	}
	if path == "" || strings.HasPrefix(path, "/") {
		return nil, fmt.Errorf("gitx: invalid path %q", path)
	}
	b, err := in(repoDir).git(ctx, "cat-file", "blob", commit+":"+path)
	if stderrHas(err, "does not exist in") || stderrHas(err, "exists on disk, but not in") {
		return nil, fmt.Errorf("gitx: %s not in %s: %w", path, commit, fs.ErrNotExist)
	}
	return b, err
}
