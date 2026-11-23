// Package fsstore owns the files of the config home that are not SQLite: the
// per-attempt redacted logs (§5.5) and the attempt-scoped artifacts (§5.6).
//
// It holds no job state. The two log cursors live in the store package's
// attempts table; this package only computes the values to commit and does
// the file IO. Every artifact operation goes through os.Root, so no path can
// leave its attempt directory.
package fsstore

import (
	"errors"
	"fmt"
	"os"
	"runtime"
)

// Default limits (§2.2 limits.artifact_max_mb, §5.6).
const (
	DefaultArtifactMaxBytes = 500 << 20
	DefaultArtifactMaxFiles = 2000
)

// Options are the artifact limits, per attempt. Zero values take the defaults.
type Options struct {
	ArtifactMaxBytes int64 // limits.artifact_max_mb, expanded
	ArtifactMaxFiles int
}

// Store is rooted at the config home.
type Store struct {
	logs      *os.Root // <home>/logs
	artifacts *os.Root // <home>/artifacts
	maxBytes  int64
	maxFiles  int
}

// Open creates <home>/logs and <home>/artifacts if needed and roots the store
// there.
func Open(home string, opt Options) (*Store, error) {
	if opt.ArtifactMaxBytes <= 0 {
		opt.ArtifactMaxBytes = DefaultArtifactMaxBytes
	}
	if opt.ArtifactMaxFiles <= 0 {
		opt.ArtifactMaxFiles = DefaultArtifactMaxFiles
	}
	s := &Store{maxBytes: opt.ArtifactMaxBytes, maxFiles: opt.ArtifactMaxFiles}
	var err error
	if s.logs, err = openDir(home, "logs"); err != nil {
		return nil, err
	}
	if s.artifacts, err = openDir(home, "artifacts"); err != nil {
		s.logs.Close()
		return nil, err
	}
	return s, nil
}

func openDir(home, name string) (*os.Root, error) {
	if err := os.MkdirAll(home, 0o700); err != nil {
		return nil, fmt.Errorf("fsstore: %w", err)
	}
	h, err := os.OpenRoot(home)
	if err != nil {
		return nil, fmt.Errorf("fsstore: %w", err)
	}
	defer h.Close()
	if err := h.Mkdir(name, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, fmt.Errorf("fsstore: %w", err)
	}
	r, err := h.OpenRoot(name)
	if err != nil {
		return nil, fmt.Errorf("fsstore: %w", err)
	}
	return r, nil
}

// Close releases the directory handles.
func (s *Store) Close() error {
	return errors.Join(s.logs.Close(), s.artifacts.Close())
}

// ErrBadID is returned for an attempt ID that is not a plain name.
var ErrBadID = errors.New("fsstore: invalid attempt id")

// checkID accepts the characters of an ID or of a test name, never a path.
func checkID(id string) error {
	if id == "" || len(id) > 64 {
		return ErrBadID
	}
	for _, c := range id {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '_':
		default:
			return ErrBadID
		}
	}
	return nil
}

// syncDir makes the creation of an entry in dir durable. Windows cannot fsync
// a directory handle, and has no need to.
func syncDir(dir *os.Root) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	d, err := dir.Open(".")
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
