// Package workspace turns a lease bundle into the checkout a job runs in
// (DESIGN §5.3 step 6). Under the worker's work directory it owns
//
//	repos/<project>.git                 bare mirror, fed by hub bundles
//	ws/<project>/<job>/<n>              one git worktree per running slot of a job
//	cache/<project>/<key>/<path>        container-mode cache directories
//
// Slots of one worker run jobs side by side, so every Acquire takes the lowest
// free index n of its job. The index registry is in memory: one process owns a
// work directory (W-M2, one process per worker ID), so no lock file is kept.
// Release frees the index, not the directory: the worktree stays for the next
// job, which is what keeps `reuse` and the declared caches warm.
//
// Workspace rules (§2.1), applied on every Acquire after `checkout -f`:
//
//   - clean (the default): `git clean -ffdx`. Nothing a previous job left
//     behind survives, ignored files and nested repositories included, except
//     the declared cache paths that lie inside the workspace.
//   - reuse: `git clean -ffd`. Ignored files survive (the author owns their
//     staleness); untracked files that are not ignored are still removed.
//     Declared cache paths are spared as well.
//
// A cache path is relative (inside the workspace, slash-separated, spared by
// the clean), absolute, or starts with `~` (host-native). Host-native paths
// are never touched here and need no mount in native mode: workspace does not
// expand `~`, the job's own shell does, against the HOME the executor gives
// it, which is the worker user's home. In container mode CacheMounts binds
// each relative path under /work and each POSIX-absolute path at the same
// path, from work/cache; a `~` path has no home inside an image and is not
// mounted (the job still runs, with that cache cold). With UseCacheVolumes
// (R6-10, Windows workers, whose Docker engine is a VM) each such path is a
// Docker named volume instead; work/cache keeps the key's directory and stamp
// for bookkeeping only.
//
// Git runs hermetically (no system or global config, no hooks, no prompts):
// these repositories are the worker's own.
package workspace

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/SaadoGit/ciproxy/internal/contain"
	"github.com/SaadoGit/ciproxy/internal/gitx"
	"github.com/SaadoGit/ciproxy/internal/manifest"
)

var (
	projectRe = regexp.MustCompile(`^[a-z0-9-]+$`)
	jobRe     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)
	shaRe     = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

// Store is the worker's work directory.
type Store struct {
	root string // absolute work directory

	mu   sync.Mutex
	busy map[string]map[int]bool // "<project>/<job>" -> indexes in use

	gitMu sync.Mutex // worktree add/prune rewrite the mirror's worktree registry

	active map[string]int // "<project>/<safeKey>" -> held Workspaces using that cache key; guarded by mu
	// removing holds the key hashes (volumeKeyHash) whose volumes Sweep is
	// deleting: CacheMounts waits for them as for a held key. Guarded by mu.
	removing map[string]bool
	// freed is closed, and replaced, whenever a cache key stops being held:
	// a Workspace waiting for a key re-checks then. Guarded by mu.
	freed chan struct{}

	clock atomic.Pointer[func() time.Time]

	vols *CacheVolumes // nil: container caches are host directories
}

// CacheVolumes is how a Store sizes and removes the Docker volumes that hold
// container caches (R6-10). The Store never runs docker itself; workerd
// passes contain.CacheVolumeSizes and contain.RemoveCacheVolumes.
type CacheVolumes struct {
	// Sizes lists the volumes named with contain.CacheVolumePrefix and their bytes.
	Sizes func(ctx context.Context) (map[string]int64, error)
	// Remove deletes the named volumes.
	Remove func(ctx context.Context, names []string) error
}

// UseCacheVolumes makes container cache paths Docker named volumes instead of
// bind mounts of work/cache (nil restores bind mounts). Call it before the
// first Acquire.
func (s *Store) UseCacheVolumes(v *CacheVolumes) { s.vols = v }

// volumeKeyHash names one cache key ("<project>/<safeKey>") among volumes.
func volumeKeyHash(held string) string {
	sum := sha256.Sum256([]byte(held))
	return hex.EncodeToString(sum[:8])
}

// volumeKeyPrefix starts the name of every volume of one cache key.
func volumeKeyPrefix(held string) string {
	return contain.CacheVolumePrefix + volumeKeyHash(held) + "-"
}

// cacheVolumeName is the volume of one path (safeName) of one cache key.
func cacheVolumeName(held, safePath string) string {
	sum := sha256.Sum256([]byte(safePath))
	return volumeKeyPrefix(held) + hex.EncodeToString(sum[:4])
}

// Open uses workDir (the `work/` directory of the config home), creating it.
func Open(workDir string) (*Store, error) {
	root, err := filepath.Abs(workDir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, err
	}
	return &Store{root: root, busy: map[string]map[int]bool{}, active: map[string]int{},
		removing: map[string]bool{}, freed: make(chan struct{})}, nil
}

// SetClock replaces the clock that stamps last-used times (default time.Now).
func (s *Store) SetClock(fn func() time.Time) {
	if fn == nil {
		fn = time.Now
	}
	s.clock.Store(&fn)
}

func (s *Store) now() time.Time {
	if fn := s.clock.Load(); fn != nil {
		return (*fn)()
	}
	return time.Now()
}

func (s *Store) mirror(project string) string {
	return filepath.Join(s.root, "repos", project+".git")
}

// Have lists the tips the mirror of project holds: the `have` of a bundle
// request. A project with no mirror yet has none.
func (s *Store) Have(ctx context.Context, project string) ([]string, error) {
	if !projectRe.MatchString(project) {
		return nil, fmt.Errorf("workspace: invalid project %q", project)
	}
	return gitx.HaveTips(ctx, s.mirror(project))
}

// Fetch fetches a hub bundle into the mirror of project, creating it.
// gitx.ErrNeedFull passes through unchanged.
func (s *Store) Fetch(ctx context.Context, project, bundlePath string) error {
	if !projectRe.MatchString(project) {
		return fmt.Errorf("workspace: invalid project %q", project)
	}
	return gitx.FetchBundle(ctx, s.mirror(project), bundlePath)
}

// Workspace is one slot's checkout.
type Workspace struct {
	s       *Store
	project string
	job     string
	cache   []manifest.CacheDir
	dir     string
	n       int
	once    sync.Once

	workspaceRule manifest.Workspace // the job's rule, applied again by Release
	keep          []string           // in-workspace cache patterns the post-job trim spares

	mu        sync.Mutex
	cacheKeys []string // "<project>/<safeKey>" entries CacheMounts registered as active
}

// Dir is the checkout: the job's working directory.
func (w *Workspace) Dir() string { return w.dir }

// Index is n in work/ws/<project>/<job>/<n>.
func (w *Workspace) Index() int { return w.n }

// trimTimeout bounds the post-job `git clean`.
const trimTimeout = 30 * time.Second

// Release frees the index for the next Acquire of the job. The directory
// stays, but a `clean` job's untracked and ignored files are removed first
// (declared in-workspace caches spared) so build output does not sit idle
// between runs; `reuse` keeps its ignored files. The trim is best-effort: a
// broken worktree never blocks the release. It is idempotent.
func (w *Workspace) Release() {
	w.once.Do(func() {
		if _, err := os.Stat(filepath.Join(w.dir, ".git")); err == nil {
			if w.workspaceRule != manifest.WorkspaceReuse {
				ctx, cancel := context.WithTimeout(context.Background(), trimTimeout)
				args := []string{"clean", "--quiet", "-ffdx"}
				for _, p := range w.keep {
					args = append(args, "-e", p)
				}
				_ = git(ctx, w.dir, args...)
				cancel()
			}
			w.s.stampWorktree(w.project, w.job, w.n, w.s.now())
		}
		w.mu.Lock()
		keys := w.cacheKeys
		w.cacheKeys = nil
		w.mu.Unlock()
		now := w.s.now()
		for _, k := range keys {
			w.s.stampCache(k, now)
		}
		w.s.free(w.project, w.job, w.n, keys)
	})
}

func (s *Store) claim(project, job string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := project + "/" + job
	if s.busy[k] == nil {
		s.busy[k] = map[int]bool{}
	}
	n := 0
	for s.busy[k][n] {
		n++
	}
	s.busy[k][n] = true
	return n
}

// wakeWaitersLocked tells every Workspace waiting for a cache key to look
// again. The caller holds s.mu.
func (s *Store) wakeWaitersLocked() {
	close(s.freed)
	s.freed = make(chan struct{})
}

func (s *Store) free(project, job string, n int, cacheKeys []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	released := false
	for _, ck := range cacheKeys {
		if s.active[ck]--; s.active[ck] <= 0 {
			delete(s.active, ck)
			released = true
		}
	}
	if released {
		s.wakeWaitersLocked()
	}
	k := project + "/" + job
	delete(s.busy[k], n)
	if len(s.busy[k]) == 0 {
		delete(s.busy, k)
	}
}

// Acquire gives job a checkout of commit, which the mirror of project must
// hold (Fetch first): the worktree at the lowest free index, detached at
// commit with `checkout -f`, then the job's workspace rule applied. Call
// Release when the job is over.
func (s *Store) Acquire(ctx context.Context, project, job, commit string, j manifest.Job) (*Workspace, error) {
	switch {
	case !projectRe.MatchString(project):
		return nil, fmt.Errorf("workspace: invalid project %q", project)
	case !jobRe.MatchString(job):
		return nil, fmt.Errorf("workspace: invalid job %q", job)
	case !shaRe.MatchString(commit):
		return nil, fmt.Errorf("workspace: %q is not a 40-hex commit id", commit)
	}
	var keep []string
	for _, c := range j.Cache {
		for _, p := range c.Paths {
			rel, inside, err := inWorkspace(p)
			if err != nil {
				return nil, err
			}
			if inside {
				keep = append(keep, "/"+escapePattern(rel))
			}
		}
	}
	mirror := s.mirror(project)
	if _, err := os.Stat(filepath.Join(mirror, "HEAD")); err != nil {
		return nil, fmt.Errorf("workspace: no mirror for project %q: fetch a bundle first", project)
	}

	n := s.claim(project, job)
	w := &Workspace{s: s, project: project, job: job, cache: j.Cache, n: n,
		workspaceRule: j.Workspace, keep: keep,
		dir: filepath.Join(s.root, "ws", project, job, strconv.Itoa(n))}
	if err := s.checkout(ctx, mirror, w.dir, commit); err != nil {
		w.Release()
		return nil, err
	}
	clean := []string{"clean", "--quiet", "-ffd"}
	if j.Workspace != manifest.WorkspaceReuse {
		clean = append(clean, "-x")
	}
	for _, p := range keep {
		clean = append(clean, "-e", p)
	}
	if err := git(ctx, w.dir, clean...); err != nil {
		w.Release()
		return nil, err
	}
	s.stampWorktree(project, job, n, s.now())
	return w, nil
}

// checkout leaves dir a worktree of the mirror, detached at commit with its
// tracked files reset. A worktree that cannot be reused (a crash left a lock or
// a half-made directory) is rebuilt: its warm files are lost, the job is not.
func (s *Store) checkout(ctx context.Context, mirror, dir, commit string) error {
	if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
		if err := git(ctx, dir, "checkout", "--quiet", "-f", "--detach", commit); err == nil {
			return nil
		} else if ctx.Err() != nil {
			return err
		}
	}
	s.gitMu.Lock()
	defer s.gitMu.Unlock()
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return err
	}
	if err := git(ctx, mirror, "worktree", "prune"); err != nil {
		return err
	}
	return git(ctx, mirror, "worktree", "add", "--quiet", "--force", "--detach", dir, commit)
}

// inWorkspace classifies a cache path. inside is true for a relative path,
// returned cleaned and slash-separated; host-native paths (absolute or `~`) are
// not inside. A relative path that is the workspace itself or leaves it is an error.
func inWorkspace(p string) (rel string, inside bool, err error) {
	if hostNative(p) {
		return "", false, nil
	}
	rel = path.Clean(filepath.ToSlash(p))
	if rel == "." || rel == ".." || strings.HasPrefix(rel, "../") {
		return "", false, fmt.Errorf("workspace: cache path %q is not inside the workspace", p)
	}
	return rel, true, nil
}

func hostNative(p string) bool {
	return strings.HasPrefix(p, "~") || strings.HasPrefix(p, "/") || strings.HasPrefix(p, `\`) || filepath.IsAbs(p)
}

// escapePattern makes s a literal gitignore-style pattern.
func escapePattern(s string) string {
	var b strings.Builder
	for _, r := range s {
		if strings.ContainsRune(`\*?[]!# `, r) {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// git runs `git <args>` in dir with the hermetic settings of gitx's own repositories.
func git(ctx context.Context, dir string, args ...string) error {
	full := append([]string{"-c", "core.hooksPath=" + os.DevNull, "-c", "gc.auto=0", "-c", "core.longpaths=true"}, args...)
	cmd := exec.CommandContext(ctx, "git", full...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C",
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("workspace: git %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

var (
	errNoKey    = errors.New("workspace: empty cache key")
	plainNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)
	unsafeRe    = regexp.MustCompile(`[^A-Za-z0-9._-]+`)
)

// safeName turns a rendered key or a path into one directory name: unchanged
// when it is already plain, else a readable prefix plus a hash of the original,
// so two different strings never share a directory.
func safeName(s string) string {
	if plainNameRe.MatchString(s) {
		return s
	}
	sum := sha256.Sum256([]byte(s))
	prefix := strings.Trim(unsafeRe.ReplaceAllString(s, "_"), "._-")
	if len(prefix) > 40 {
		prefix = prefix[:40]
	}
	return prefix + "-" + hex.EncodeToString(sum[:6])
}

// CacheMounts returns the mounts of the job's cache paths for container mode
// (§5.3 step 6). keyFor renders an entry's key template (the caller owns the
// template language); its result names work/cache/<project>/<key>/.
// Host directories and the mount points inside the workspace are created here,
// so docker never creates them as root. `~` paths are not mounted. With
// UseCacheVolumes a mount's Host is the path's Docker volume name, the same
// for the same key and path every time; the key's directory under work/cache
// is still created and stamped, for the janitor.
//
// A cache key is one job's at a time: two jobs writing the same directory
// (an SDK install, a package store without locks) corrupt it. When another
// Workspace of this Store holds any of the job's keys, CacheMounts calls
// onWait once with those keys and waits until all are free, then takes them
// all together, so two jobs never hold one key each and wait for the other.
// It returns ctx's error if ctx ends first.
func (w *Workspace) CacheMounts(ctx context.Context, keyFor func(manifest.CacheDir) (string, error), onWait func(keys []string)) ([]contain.Mount, error) {
	type plan struct{ key, keyDir, host, target string }
	var plans []plan
	var keys []string
	for _, c := range w.cache {
		key, err := keyFor(c)
		if err != nil {
			return nil, err
		}
		if key == "" {
			return nil, errNoKey
		}
		for _, p := range c.Paths {
			var target string
			rel, inside, err := inWorkspace(p)
			switch {
			case err != nil:
				return nil, err
			case inside:
				target = "/work/" + rel
				if err := os.MkdirAll(filepath.Join(w.dir, filepath.FromSlash(rel)), 0o755); err != nil {
					return nil, err
				}
			case strings.HasPrefix(p, "/") && path.Clean(p) != "/":
				target = path.Clean(p)
			default:
				continue
			}
			safeKey := safeName(key)
			held := w.project + "/" + safeKey
			if !slices.Contains(keys, held) {
				keys = append(keys, held)
			}
			keyDir := filepath.Join(w.s.root, "cache", w.project, safeKey)
			host := filepath.Join(keyDir, safeName(p))
			if w.s.vols != nil {
				host = cacheVolumeName(held, safeName(p))
			}
			plans = append(plans, plan{held, keyDir, host, target})
		}
	}
	// Held before the directories exist: Sweep checks and deletes under the same lock.
	if err := w.holdCaches(ctx, keys, onWait); err != nil {
		return nil, err
	}
	var mounts []contain.Mount
	for _, pl := range plans {
		dir := pl.host
		if w.s.vols != nil {
			dir = pl.keyDir // Docker creates the volume itself
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
		w.s.stampCache(pl.key, w.s.now())
		mounts = append(mounts, contain.Mount{Host: pl.host, Target: pl.target})
	}
	return mounts, nil
}

// holdCaches waits until no other Workspace holds any of keys and Sweep is
// removing none of their volumes, then marks them all as this Workspace's
// until Release, so Sweep never deletes them under a running job and no other
// job mounts them meanwhile.
func (w *Workspace) holdCaches(ctx context.Context, keys []string, onWait func([]string)) error {
	waited := false
	for {
		w.mu.Lock()
		w.s.mu.Lock()
		var busy []string
		for _, k := range keys {
			mine := slices.Contains(w.cacheKeys, k)
			if (w.s.active[k] > 0 && !mine) || (len(w.s.removing) > 0 && w.s.removing[volumeKeyHash(k)]) {
				busy = append(busy, k)
			}
		}
		if len(busy) == 0 {
			for _, k := range keys {
				if !slices.Contains(w.cacheKeys, k) {
					w.cacheKeys = append(w.cacheKeys, k)
					w.s.active[k]++
				}
			}
			w.s.mu.Unlock()
			w.mu.Unlock()
			return nil
		}
		freed := w.s.freed
		w.s.mu.Unlock()
		w.mu.Unlock()
		if !waited && onWait != nil {
			onWait(busy)
		}
		waited = true
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-freed:
		}
	}
}
