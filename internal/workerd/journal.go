package workerd

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"time"

	"github.com/SaadoGit/ciproxy/internal/contain"
)

// journal is work/leases.json: the entries contain asks the caller to record
// before a process can run user code (DESIGN §6.4), so that the next start of
// the worker can sweep what this one left behind. It holds process identities
// only (lease, pgid, start time, container label), never a secret (I8).
type journal struct {
	path string

	mu      sync.Mutex
	entries []contain.Entry
}

// load reads the file a previous worker process left; a missing file is none.
func (j *journal) load() ([]contain.Entry, error) {
	b, err := os.ReadFile(j.path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var entries []contain.Entry
	if err := json.Unmarshal(b, &entries); err != nil {
		return nil, fmt.Errorf("%s is not a lease journal: %w (check for stray job processes, then remove it)", j.path, err)
	}
	return entries, nil
}

// upsert records e under its lease and persists the file before returning, so
// a process started right after is already journaled (it is the Journal hook
// of execjob.Spec).
func (j *journal) upsert(e contain.Entry) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if i := slices.IndexFunc(j.entries, func(x contain.Entry) bool { return x.Lease == e.Lease }); i >= 0 {
		j.entries[i] = e
	} else {
		j.entries = append(j.entries, e)
	}
	return j.save()
}

// remove forgets a lease, once its tree is gone.
func (j *journal) remove(lease string) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	n := len(j.entries)
	j.entries = slices.DeleteFunc(j.entries, func(x contain.Entry) bool { return x.Lease == lease })
	if len(j.entries) == n {
		return nil
	}
	return j.save()
}

// reset empties the journal: what it listed has been swept.
func (j *journal) reset() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.entries = nil
	return j.save()
}

// save writes the file atomically (temp file, fsync, rename). The caller holds mu.
func (j *journal) save() error {
	b, err := json.Marshal(append([]contain.Entry{}, j.entries...))
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(j.path), ".leases-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, err = f.Write(append(b, '\n'))
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = renameRetry(tmp, j.path)
	}
	if err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("journal: %w", err)
	}
	return nil
}

// renameRetry is os.Rename, retried briefly on Windows. There a rename over an
// existing file fails with "Access is denied" while any other handle has the
// target open without delete sharing (a reader, an antivirus scan, the search
// indexer). Failing the journal write would fail a job's start closed, so the
// rename is retried for up to about a second before the error stands.
func renameRetry(from, to string) error {
	err := os.Rename(from, to)
	for i, wait := 0, 5*time.Millisecond; err != nil && runtime.GOOS == "windows" && i < 10; i++ {
		time.Sleep(wait)
		wait = min(2*wait, 200*time.Millisecond)
		err = os.Rename(from, to)
	}
	return err
}
