package gitx

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	"github.com/bmatcuk/doublestar/v4"
)

// TreeHash returns the scoped tree of a commit (DESIGN §4.5). With no filters it
// is the root tree id. Otherwise it is the sha256 of the `git ls-tree -r -z`
// records whose path matches paths (empty = every path) and no ignore pattern.
// Patterns are doublestar globs over slash-separated repository paths.
func TreeHash(ctx context.Context, repoDir, commit string, paths, ignore []string) (string, error) {
	if err := checkSHA(commit); err != nil {
		return "", err
	}
	if len(paths) == 0 && len(ignore) == 0 {
		return in(repoDir).out(ctx, "rev-parse", "--verify", commit+"^{tree}")
	}
	for _, p := range append(append([]string{}, paths...), ignore...) {
		if !doublestar.ValidatePattern(p) {
			return "", fmt.Errorf("gitx: invalid glob %q", p)
		}
	}
	raw, err := in(repoDir).git(ctx, "ls-tree", "-r", "-z", "--full-tree", commit)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	for _, rec := range bytes.SplitAfter(raw, []byte{0}) {
		// record: "<mode> <type> <sha>\t<path>\0"
		_, path, ok := bytes.Cut(bytes.TrimSuffix(rec, []byte{0}), []byte{'\t'})
		if !ok {
			continue
		}
		if matches(paths, string(path), true) && !matches(ignore, string(path), false) {
			h.Write(rec)
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// matches reports whether path matches any pattern; an empty list matches emptyAll.
func matches(patterns []string, path string, emptyAll bool) bool {
	if len(patterns) == 0 {
		return emptyAll
	}
	for _, p := range patterns {
		if ok, _ := doublestar.Match(p, path); ok {
			return true
		}
	}
	return false
}
