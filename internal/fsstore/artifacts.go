package fsstore

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"

	"github.com/SaadoGit/ciproxy/internal/wire"
)

var (
	// ErrUnsafePath: the path is absolute, climbs out with "..", is not a
	// clean relative path, or passes through a symlink.
	ErrUnsafePath = errors.New("fsstore: unsafe artifact path")
	// ErrTooLarge: the attempt's artifacts would exceed the byte cap.
	ErrTooLarge = errors.New("fsstore: artifacts exceed the size limit")
	// ErrTooMany: the attempt's artifacts would exceed the file cap.
	ErrTooMany = errors.New("fsstore: artifacts exceed the file limit")
)

// ArtifactInfo is one collected artifact. Path is slash-separated, relative
// to the attempt's directory.
type ArtifactInfo struct {
	Path string
	Size int64
}

// checkRel accepts a clean, relative, slash-separated path made of plain
// names: no "..", no "." elements, no leading or trailing slash, no backslash
// (a separator on Windows), no drive letter, no NUL.
func checkRel(rel string) error {
	if !fs.ValidPath(rel) || rel == "." || strings.ContainsAny(rel, "\\\x00") ||
		(len(rel) >= 2 && rel[1] == ':') {
		return fmt.Errorf("%w: %q", ErrUnsafePath, rel)
	}
	return nil
}

// attemptRoot opens artifacts/<attempt>, creating it when create is set.
// A missing directory is os.ErrNotExist otherwise.
func (s *Store) attemptRoot(attempt string, create bool) (*os.Root, error) {
	if err := checkID(attempt); err != nil {
		return nil, err
	}
	if create {
		if err := s.artifacts.Mkdir(attempt, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, err
		}
	}
	return s.artifacts.OpenRoot(attempt)
}

// noSymlinks fails if rel, or any directory leading to it, is a symlink.
// os.Root already refuses links that point outside the root; artifacts never
// serve one that points inside either. A missing component is not an error:
// the caller's open reports it.
func noSymlinks(root *os.Root, rel string) error {
	for i := 0; i <= len(rel); i++ {
		if i < len(rel) && rel[i] != '/' {
			continue
		}
		fi, err := root.Lstat(rel[:i])
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("%w: %q is a symlink", ErrUnsafePath, rel[:i])
		}
	}
	return nil
}

// usage counts the regular files of an attempt directory. Symlinks and other
// special files are not collected.
func usage(root *os.Root) (files int, bytes int64, err error) {
	err = fs.WalkDir(root.FS(), ".", func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type().IsRegular() {
			fi, err := d.Info()
			if err != nil {
				return err
			}
			files++
			bytes += fi.Size()
		}
		return nil
	})
	return files, bytes, err
}

// PutArtifact writes r to artifacts/<attempt>/<rel>, replacing a file of that
// name. The attempt's artifacts as a whole may not exceed the byte and file
// caps; on any error the partial file is removed. It returns the bytes written.
func (s *Store) PutArtifact(attempt, rel string, r io.Reader) (int64, error) {
	if err := checkRel(rel); err != nil {
		return 0, err
	}
	root, err := s.attemptRoot(attempt, true)
	if err != nil {
		return 0, err
	}
	defer root.Close()
	files, used, err := usage(root)
	if err != nil {
		return 0, err
	}
	// The file being replaced does not count against the caps.
	if fi, err := root.Lstat(rel); err == nil && fi.Mode().IsRegular() {
		files--
		used -= fi.Size()
	}
	if files >= s.maxFiles {
		return 0, ErrTooMany
	}
	return writeFile(root, rel, r, s.maxBytes-used)
}

// writeFile creates rel (and its parents) and copies at most budget bytes.
func writeFile(root *os.Root, rel string, r io.Reader, budget int64) (int64, error) {
	if err := noSymlinks(root, rel); err != nil {
		return 0, err
	}
	if dir := path.Dir(rel); dir != "." {
		if err := root.MkdirAll(dir, 0o700); err != nil {
			return 0, err
		}
	}
	f, err := root.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(f, io.LimitReader(r, budget+1))
	if err == nil && n > budget {
		err = ErrTooLarge
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		root.Remove(rel)
		return 0, err
	}
	return n, nil
}

// ListArtifacts returns the regular files under the attempt's directory in
// path order. Symlinks are not collected, and the root-level ciproxy-result.json
// (consumed by the hub) is not a user artifact (§5.6). An attempt with no
// directory has none.
func (s *Store) ListArtifacts(attempt string) ([]ArtifactInfo, error) {
	root, err := s.attemptRoot(attempt, false)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer root.Close()
	var out []ArtifactInfo
	err = fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.Type().IsRegular() || p == wire.ResultFile {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		out = append(out, ArtifactInfo{Path: p, Size: fi.Size()})
		return nil
	})
	return out, err
}

// OpenArtifact opens artifacts/<attempt>/<rel> for reading. The path must be
// clean and relative and may not pass through a symlink, and the target must
// be a regular file: anything else is ErrUnsafePath. The hub also reads
// ciproxy-result.json through here.
func (s *Store) OpenArtifact(attempt, rel string) (*os.File, error) {
	if err := checkRel(rel); err != nil {
		return nil, err
	}
	root, err := s.attemptRoot(attempt, false)
	if err != nil {
		return nil, err
	}
	defer root.Close() // the open file stays valid
	if err := noSymlinks(root, rel); err != nil {
		return nil, err
	}
	if fi, err := root.Lstat(rel); err != nil {
		return nil, err
	} else if !fi.Mode().IsRegular() { // also keeps a FIFO from blocking the open
		return nil, fmt.Errorf("%w: %q is not a regular file", ErrUnsafePath, rel)
	}
	return root.Open(rel)
}

// RemoveArtifact deletes one regular file of the attempt through its os.Root
// (a symlink is refused, never followed). A file that does not exist is not an
// error.
func (s *Store) RemoveArtifact(attempt, rel string) error {
	if err := checkRel(rel); err != nil {
		return err
	}
	root, err := s.attemptRoot(attempt, false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer root.Close()
	if err := noSymlinks(root, rel); err != nil {
		return err
	}
	if err := root.Remove(rel); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// RemoveArtifacts deletes the attempt's whole artifact directory.
func (s *Store) RemoveArtifacts(attempt string) error {
	if err := checkID(attempt); err != nil {
		return err
	}
	return s.artifacts.RemoveAll(attempt)
}
