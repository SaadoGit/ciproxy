package workspace

// The worker janitor (R6-6): last-used stamps and Sweep, which keeps ws/ and
// cache/ inside a byte budget. A stamp is a sidecar file holding unix seconds,
// kept next to the entry, never inside a worktree, so `git clean -ffdx` cannot
// remove it:
//
//	ws/<project>/<job>/.used-<n>        for ws/<project>/<job>/<n>
//	cache/<project>/.used-<safeKey>     for cache/<project>/<safeKey>
//
// Entries without a stamp (made before R6-6) fall back to the directory's
// modification time.

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// SweepOptions are the limits of one Sweep. A zero limit is disabled.
type SweepOptions struct {
	MaxWorkBytes     int64                 // cap on total bytes under ws/ + cache/
	MinFreeDiskBytes int64                 // floor on the volume's free bytes
	WSTTL            time.Duration         // evict non-busy worktrees idle longer than this
	Now              time.Time             // zero = the store clock
	DiskFree         func() (int64, error) // volume free bytes; nil disables the floor
}

// SweepReport says what a Sweep removed.
type SweepReport struct {
	RemovedWorktrees int
	RemovedCaches    int
	ReclaimedBytes   int64
	UsedBytes        int64 // bytes under ws/ + cache/ after the sweep
}

func (s *Store) stampWorktree(project, job string, n int, now time.Time) {
	stampFile(filepath.Join(s.root, "ws", project, job, ".used-"+strconv.Itoa(n)), now)
}

// stampCache stamps "<project>/<safeKey>".
func (s *Store) stampCache(projectKey string, now time.Time) {
	project, key, _ := strings.Cut(projectKey, "/")
	stampFile(filepath.Join(s.root, "cache", project, ".used-"+key), now)
}

// stampFile is best-effort: a missing stamp only makes the entry look as old as
// its directory.
func stampFile(p string, now time.Time) {
	if err := os.WriteFile(p, []byte(strconv.FormatInt(now.Unix(), 10)), 0o644); err != nil {
		return
	}
	_ = os.Chtimes(p, now, now)
}

// lastUsed reads the stamp, or falls back to the modification time of dir.
func lastUsed(stamp, dir string) time.Time {
	if b, err := os.ReadFile(stamp); err == nil {
		if sec, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64); err == nil {
			return time.Unix(sec, 0)
		}
	}
	if fi, err := os.Stat(dir); err == nil {
		return fi.ModTime()
	}
	return time.Time{}
}

// dirSize is the bytes of the files under dir (0 when it does not exist).
func dirSize(dir string) int64 {
	var total int64
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if fi, err := d.Info(); err == nil {
			total += fi.Size()
		}
		return nil
	})
	return total
}

// entrySize is an entry's directory plus its stamp.
func entrySize(dir, stamp string) int64 {
	n := dirSize(dir)
	if fi, err := os.Lstat(stamp); err == nil {
		n += fi.Size()
	}
	return n
}

type wsEntry struct {
	project, job string
	n            int
	dir, stamp   string
	last         time.Time
}

type cacheEntry struct {
	project, key string
	dir, stamp   string
	last         time.Time
}

func (s *Store) listWorktrees() []wsEntry {
	var out []wsEntry
	wsRoot := filepath.Join(s.root, "ws")
	projects, _ := os.ReadDir(wsRoot)
	for _, p := range projects {
		if !p.IsDir() {
			continue
		}
		jobs, _ := os.ReadDir(filepath.Join(wsRoot, p.Name()))
		for _, j := range jobs {
			if !j.IsDir() {
				continue
			}
			jobDir := filepath.Join(wsRoot, p.Name(), j.Name())
			slots, _ := os.ReadDir(jobDir)
			for _, sl := range slots {
				n, err := strconv.Atoi(sl.Name())
				if err != nil || n < 0 || !sl.IsDir() {
					continue
				}
				e := wsEntry{project: p.Name(), job: j.Name(), n: n,
					dir: filepath.Join(jobDir, sl.Name()), stamp: filepath.Join(jobDir, ".used-"+sl.Name())}
				e.last = lastUsed(e.stamp, e.dir)
				out = append(out, e)
			}
		}
	}
	return out
}

func (s *Store) listCaches() []cacheEntry {
	var out []cacheEntry
	root := filepath.Join(s.root, "cache")
	projects, _ := os.ReadDir(root)
	for _, p := range projects {
		if !p.IsDir() {
			continue
		}
		keys, _ := os.ReadDir(filepath.Join(root, p.Name()))
		for _, k := range keys {
			if !k.IsDir() {
				continue
			}
			e := cacheEntry{project: p.Name(), key: k.Name(),
				dir:   filepath.Join(root, p.Name(), k.Name()),
				stamp: filepath.Join(root, p.Name(), ".used-"+k.Name())}
			e.last = lastUsed(e.stamp, e.dir)
			out = append(out, e)
		}
	}
	return out
}

// claimSlot takes slot n of a job unless it is busy.
func (s *Store) claimSlot(project, job string, n int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := project + "/" + job
	if s.busy[k][n] {
		return false
	}
	if s.busy[k] == nil {
		s.busy[k] = map[int]bool{}
	}
	s.busy[k][n] = true
	return true
}

// evictWorktree deletes one worktree and its stamp unless its slot is busy.
// The slot is held while the files go, so no Acquire can reuse the index.
func (s *Store) evictWorktree(ctx context.Context, e wsEntry) (bytes int64, evicted bool, err error) {
	if !s.claimSlot(e.project, e.job, e.n) {
		return 0, false, nil
	}
	defer s.free(e.project, e.job, e.n, nil)

	bytes = entrySize(e.dir, e.stamp)
	if err := os.RemoveAll(e.dir); err != nil {
		return 0, false, err
	}
	_ = os.Remove(e.stamp)
	mirror := s.mirror(e.project)
	if _, statErr := os.Stat(filepath.Join(mirror, "HEAD")); statErr == nil {
		s.gitMu.Lock()
		err = git(ctx, mirror, "worktree", "prune")
		s.gitMu.Unlock()
	}
	s.removeEmptyParents(e)
	return bytes, true, err
}

// removeEmptyParents drops the job and project directories once nothing is in
// them, never ws/ itself. It runs under the store lock while the caller holds
// its slot, so no Acquire can be creating a directory in between.
func (s *Store) removeEmptyParents(e wsEntry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.busy[e.project+"/"+e.job]) <= 1 {
		jobDir := filepath.Dir(e.dir)
		_ = os.Remove(jobDir) // fails while any worktree or stamp is left
		for k := range s.busy {
			if strings.HasPrefix(k, e.project+"/") && k != e.project+"/"+e.job {
				return
			}
		}
		_ = os.Remove(filepath.Dir(jobDir))
	}
}

// evictCache deletes one cache key directory unless a running job holds it.
// The check and the delete share the store lock; CacheMounts registers a key
// under the same lock before it creates the directory.
func (s *Store) evictCache(e cacheEntry) (bytes int64, evicted bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active[e.project+"/"+e.key] > 0 {
		return 0, false, nil
	}
	bytes = entrySize(e.dir, e.stamp)
	if err := os.RemoveAll(e.dir); err != nil {
		return 0, false, err
	}
	_ = os.Remove(e.stamp)
	return bytes, true, nil
}

// Sweep keeps ws/ and cache/ inside the limits of opt. It never touches a busy
// worktree or a cache key a running job holds. Order: worktrees idle past
// WSTTL; then, while over MaxWorkBytes or under MinFreeDiskBytes, the other
// worktrees (burst slots n>0 before primary slots, oldest first), and only
// then cache keys, oldest first. It stops as soon as the limits hold or
// nothing evictable is left; the first error of a failed removal is returned
// with the report of what did go.
func (s *Store) Sweep(ctx context.Context, opt SweepOptions) (SweepReport, error) {
	var rep SweepReport
	var errs []error
	now := opt.Now
	if now.IsZero() {
		now = s.now()
	}

	evictWS := func(e wsEntry) bool {
		b, ok, err := s.evictWorktree(ctx, e)
		if err != nil {
			errs = append(errs, err)
		}
		if ok {
			rep.RemovedWorktrees++
			rep.ReclaimedBytes += b
		}
		return ok
	}

	wts := s.listWorktrees()
	sort.Slice(wts, func(i, j int) bool {
		if !wts[i].last.Equal(wts[j].last) {
			return wts[i].last.Before(wts[j].last)
		}
		return wts[i].dir < wts[j].dir
	})
	evicted := make([]bool, len(wts))
	if opt.WSTTL > 0 {
		cutoff := now.Add(-opt.WSTTL)
		for i, e := range wts {
			if ctx.Err() != nil {
				return rep, ctx.Err()
			}
			if e.last.Before(cutoff) {
				evicted[i] = evictWS(e)
			}
		}
	}

	rep.UsedBytes = dirSize(filepath.Join(s.root, "ws")) + dirSize(filepath.Join(s.root, "cache"))
	over := func() bool {
		if opt.MaxWorkBytes > 0 && rep.UsedBytes > opt.MaxWorkBytes {
			return true
		}
		if opt.MinFreeDiskBytes > 0 && opt.DiskFree != nil {
			if free, err := opt.DiskFree(); err == nil && free < opt.MinFreeDiskBytes {
				return true
			}
		}
		return false
	}

	if over() {
		var rest []wsEntry
		for i, e := range wts {
			if !evicted[i] {
				rest = append(rest, e)
			}
		}
		sort.SliceStable(rest, func(i, j int) bool {
			bi, bj := rest[i].n > 0, rest[j].n > 0
			if bi != bj {
				return bi
			}
			if !rest[i].last.Equal(rest[j].last) {
				return rest[i].last.Before(rest[j].last)
			}
			return rest[i].dir < rest[j].dir
		})
		for _, e := range rest {
			if !over() {
				break
			}
			if ctx.Err() != nil {
				return rep, ctx.Err()
			}
			before := rep.ReclaimedBytes
			if evictWS(e) {
				rep.UsedBytes -= rep.ReclaimedBytes - before
			}
		}
	}

	if over() {
		caches := s.listCaches()
		sort.Slice(caches, func(i, j int) bool {
			if !caches[i].last.Equal(caches[j].last) {
				return caches[i].last.Before(caches[j].last)
			}
			return caches[i].dir < caches[j].dir
		})
		for _, e := range caches {
			if !over() {
				break
			}
			if ctx.Err() != nil {
				return rep, ctx.Err()
			}
			b, ok, err := s.evictCache(e)
			if err != nil {
				errs = append(errs, err)
			}
			if ok {
				rep.RemovedCaches++
				rep.ReclaimedBytes += b
				rep.UsedBytes -= b
			}
		}
	}
	return rep, errors.Join(errs...)
}
