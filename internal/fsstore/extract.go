package fsstore

import (
	"archive/zip"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
)

// ExtractStats is what ExtractZip wrote.
type ExtractStats struct {
	Files int
	Bytes int64
}

// ExtractZip unpacks zr into artifacts/<attempt>/ (§5.6). Nothing is written
// unless every entry passes first: no absolute path, no ".." element, no
// symlink or other special file, and the declared sizes and entry counts fit
// the attempt's remaining caps. Declared sizes can lie, so the bytes actually
// expanded are counted too; past the cap the extraction stops with
// ErrTooLarge. On any error the files this call created are removed.
//
// Backslashes in entry names are read as separators. Directory entries count
// against the file cap separately from files.
func (s *Store) ExtractZip(attempt string, zr *zip.Reader) (ExtractStats, error) {
	if err := checkID(attempt); err != nil {
		return ExtractStats{}, err
	}
	root, err := s.attemptRoot(attempt, true)
	if err != nil {
		return ExtractStats{}, err
	}
	defer root.Close()
	return extractInto(root, zr, s.maxFiles, s.maxBytes)
}

// ExtractZipDir is ExtractZip into an arbitrary directory (created if missing),
// for an adapter's FetchArtifacts, which receives the attempt's directory as a
// path (DESIGN §3, §5.6). The same rules apply, with the caps given: maxFiles
// entries and maxBytes expanded bytes in the directory's total.
func ExtractZipDir(dir string, zr *zip.Reader, maxFiles int, maxBytes int64) (ExtractStats, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return ExtractStats{}, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return ExtractStats{}, err
	}
	defer root.Close()
	return extractInto(root, zr, maxFiles, maxBytes)
}

func extractInto(root *os.Root, zr *zip.Reader, maxFiles int, maxBytes int64) (ExtractStats, error) {
	type entry struct {
		rel string
		f   *zip.File
		dir bool
	}
	var entries []entry
	var files, dirs int
	var declared uint64
	for _, f := range zr.File {
		name := strings.ReplaceAll(f.Name, "\\", "/")
		dir := strings.HasSuffix(name, "/")
		rel := strings.TrimSuffix(name, "/")
		if err := checkRel(rel); err != nil {
			return ExtractStats{}, fmt.Errorf("%w (zip entry %q)", err, f.Name)
		}
		switch mode := f.Mode(); {
		case dir && mode.IsDir():
			dirs++
		case !dir && mode.IsRegular():
			files++
			declared += f.UncompressedSize64
		default:
			return ExtractStats{}, fmt.Errorf("%w: zip entry %q is a link or special file", ErrUnsafePath, f.Name)
		}
		entries = append(entries, entry{rel, f, dir})
	}

	haveFiles, haveBytes, err := usage(root)
	if err != nil {
		return ExtractStats{}, err
	}
	if haveFiles+files > maxFiles || dirs > maxFiles {
		return ExtractStats{}, ErrTooMany
	}
	budget := maxBytes - haveBytes
	if declared > uint64(max(budget, 0)) {
		return ExtractStats{}, ErrTooLarge
	}

	var created []string
	var stats ExtractStats
	fail := func(err error) (ExtractStats, error) {
		for _, rel := range created {
			root.Remove(rel)
		}
		return ExtractStats{}, err
	}
	for _, e := range entries {
		if e.dir {
			if err := noSymlinks(root, e.rel); err != nil {
				return fail(err)
			}
			if err := root.MkdirAll(e.rel, 0o700); err != nil {
				return fail(err)
			}
			continue
		}
		rc, err := e.f.Open()
		if err != nil {
			return fail(err)
		}
		_, statErr := root.Lstat(e.rel)
		n, err := writeFile(root, e.rel, rc, budget-stats.Bytes)
		rc.Close()
		if err != nil {
			return fail(err)
		}
		if errors.Is(statErr, fs.ErrNotExist) {
			created = append(created, e.rel)
		}
		stats.Files++
		stats.Bytes += n
	}
	return stats, nil
}
