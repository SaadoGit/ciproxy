package execjob

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/bmatcuk/doublestar/v4"

	"github.com/SaadoGit/ciproxy/internal/wire"
)

// collectArtifacts copies the regular files of dir that match one of globs into
// outDir at their slash-separated path relative to dir. It walks the tree
// itself and never follows a symlink: a matched symlink is skipped and so is a
// directory reached through one, so nothing outside dir can be collected. The
// result file and, when outDir lies inside dir, outDir itself are never taken.
func collectArtifacts(dir, outDir string, globs []string) ([]wire.Artifact, error) {
	if len(globs) == 0 {
		return nil, nil
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("execjob: artifacts: %w", err)
	}
	defer root.Close()
	var out []wire.Artifact
	err = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == outDir {
			return fs.SkipDir
		}
		if !d.Type().IsRegular() { // directories are walked into; symlinks and devices are not files
			return nil
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if rel == wire.ResultFile || !matchesAny(globs, rel) {
			return nil
		}
		size, err := copyArtifact(root, rel, filepath.Join(outDir, filepath.FromSlash(rel)))
		if err != nil {
			return err
		}
		out = append(out, wire.Artifact{Path: rel, Size: size})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("execjob: artifacts: %w", err)
	}
	return out, nil
}

func matchesAny(globs []string, rel string) bool {
	for _, g := range globs {
		if ok, _ := doublestar.Match(g, rel); ok {
			return true
		}
	}
	return false
}

// copyArtifact copies root/rel to dst. The file is opened through the root, so a
// symlink swapped in after the walk cannot lead outside, and must still be the
// regular file the walk saw.
func copyArtifact(root *os.Root, rel, dst string) (int64, error) {
	want, err := root.Lstat(rel)
	if err != nil {
		return 0, err
	}
	in, err := root.Open(rel)
	if err != nil {
		return 0, err
	}
	defer in.Close()
	got, err := in.Stat()
	if err != nil {
		return 0, err
	}
	if !got.Mode().IsRegular() || !os.SameFile(want, got) {
		return 0, fmt.Errorf("%s changed while it was collected", rel)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return 0, err
	}
	mode := fs.FileMode(0o644)
	if got.Mode().Perm()&0o111 != 0 {
		mode = 0o755
	}
	f, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(f, in)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return n, err
}
