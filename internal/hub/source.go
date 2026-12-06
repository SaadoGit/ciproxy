package hub

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/bmatcuk/doublestar/v4"

	"github.com/SaadoGit/ciproxy/internal/gitx"
	"github.com/SaadoGit/ciproxy/internal/manifest"
	"github.com/SaadoGit/ciproxy/internal/store"
	"github.com/SaadoGit/ciproxy/internal/wire"
)

// Source intake (§5.3). Legs exist only after the hub pinned the commit and
// read the manifest from it itself (I4): the client sends neither manifest
// nor hash. Git work runs under a per-project lock, never inside a store
// transaction.

const (
	sourceTimeout = 10 * time.Minute // pending this long ⇒ errored (source_timeout)
	manifestPath  = ".ciproxy.yaml"
)

var (
	projectRe = regexp.MustCompile(`^[a-z0-9-]+$`) // also a safe repos/<project>.git name
	shaRe     = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

// apiError is an error with its HTTP answer.
type apiError struct {
	status int
	code   wire.ErrorCode
	msg    string
}

func (e *apiError) Error() string { return e.msg }

func errorf(status int, code wire.ErrorCode, format string, a ...any) error {
	return &apiError{status, code, fmt.Sprintf(format, a...)}
}

func (h *Hub) repo(project string) string { return filepath.Join(h.opt.Home, "repos", project+".git") }

func (h *Hub) lockProject(project string) func() {
	h.projMu.Lock()
	m := h.projLocks[project]
	if m == nil {
		m = &sync.Mutex{}
		h.projLocks[project] = m
	}
	h.projMu.Unlock()
	m.Lock()
	return m.Unlock
}

// submit is POST /v1/runs from the client named client: idempotent per
// submission_id. A replay returns the original run untouched, its texts
// included, and supersedes nothing (§4.6).
func (h *Hub) submit(ctx context.Context, client string, in wire.SubmitRequest) (wire.SubmitResponse, error) {
	if in.SubmissionID == "" || in.Target == "" || !projectRe.MatchString(in.Project) || !shaRe.MatchString(in.Commit) {
		return wire.SubmitResponse{}, errorf(http.StatusBadRequest, wire.CodeInvalid,
			"submission_id, target, project ([a-z0-9-]+) and commit (full SHA) are required")
	}
	if h.cfg.Hub.RequireTitle && strings.TrimSpace(in.Title) == "" {
		return wire.SubmitResponse{}, errorf(http.StatusBadRequest, wire.CodeInvalid,
			"title: required by this hub (hub.require_title)")
	}
	if err := wire.CheckRunTexts(in.Title, in.Description); err != nil {
		return wire.SubmitResponse{}, errorf(http.StatusBadRequest, wire.CodeInvalid, "%v", err)
	}
	if h.cfg.Projects[in.Project].CommitStatus.Provider != "" {
		in.Flags.Report = true // §7.2: commit_status reports every run, a stored fact of the run
	}
	defer h.lockProject(in.Project)()
	// The texts are stored redacted (§6.3); they never reach the job hash,
	// the cache, supersede or dedupe.
	run, created, err := h.db.SubmitRun(ctx, store.NewRun{ID: h.newID(), SubmissionID: in.SubmissionID,
		Project: in.Project, Target: in.Target, Branch: in.Branch, CommitSHA: in.Commit, Flags: in.Flags,
		Title: h.scrubText(in.Title), Description: h.scrubText(in.Description), Client: client, Now: h.clock.Now()})
	if err != nil {
		return wire.SubmitResponse{}, err
	}
	if created {
		h.notify()
		signal(h.srcWake)
		if _, err := h.pinPresent(ctx, run); err != nil {
			h.logf("hub: run %s: %s", run.ID, h.scrubText(err.Error()))
		}
		d, err := h.db.GetRun(ctx, run.ID)
		if err != nil {
			return wire.SubmitResponse{}, err
		}
		run = d.Run
	}
	out := wire.SubmitResponse{RunID: run.ID, Source: run.SourceState}
	if run.SourceState == wire.SourcePending {
		if out.Have, err = gitx.HaveTips(ctx, h.repo(run.Project)); err != nil {
			return wire.SubmitResponse{}, err
		}
	}
	return out, nil
}

// pinPresent pins the run's commit if the hub already holds it and makes the
// run ready (§5.3 step 4). The caller holds the project lock.
func (h *Hub) pinPresent(ctx context.Context, run store.Run) (bool, error) {
	ok, err := gitx.PinIfPresent(ctx, h.repo(run.Project), run.ID, run.CommitSHA)
	if err != nil || !ok {
		return false, err
	}
	return true, h.makeReady(ctx, run)
}

// upload is PUT /v1/runs/{id}/bundle (§5.3 step 3). Idempotent: a run whose
// commit is already pinned answers 204 without reading the body.
func (h *Hub) upload(ctx context.Context, runID string, body io.Reader) error {
	d, err := h.db.GetRun(ctx, runID)
	if err != nil {
		return err
	}
	run := d.Run
	repo := h.repo(run.Project)
	settled := func(run store.Run) (bool, error) {
		if run.SourceState == wire.SourcePending && run.State == wire.RunActive {
			return false, nil
		}
		if gitx.Pinned(ctx, repo, run.ID, run.CommitSHA) {
			return true, nil
		}
		return true, errorf(http.StatusConflict, wire.CodeStale, "run %s is %s (%s)", run.ID, run.State, run.Error)
	}
	if done, err := settled(run); done {
		return err
	}
	unlock := h.lockProject(run.Project)
	ok, err := h.pinPresent(ctx, run)
	unlock()
	if ok || err != nil {
		return h.readyErr(err)
	}

	// Spool the body outside the lock, then verify and pin under it.
	limit := int64(h.cfg.Limits.BundleMaxMB) << 20
	spool := filepath.Join(h.opt.Home, "tmp")
	if err := os.MkdirAll(spool, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(spool, "bundle-*")
	if err != nil {
		return err
	}
	defer func() { f.Close(); os.Remove(f.Name()) }()
	n, err := io.Copy(f, io.LimitReader(body, limit+1))
	if err != nil {
		return errorf(http.StatusBadRequest, wire.CodeInvalid, "reading the bundle: %v", err)
	}
	if n > limit {
		return errorf(http.StatusRequestEntityTooLarge, wire.CodeTooLarge, "bundle over limits.bundle_max_mb (%d MB)", h.cfg.Limits.BundleMaxMB)
	}
	if err := f.Close(); err != nil {
		return err
	}

	defer h.lockProject(run.Project)()
	if d, err = h.db.GetRun(ctx, runID); err != nil {
		return err
	}
	if done, err := settled(d.Run); done {
		return err
	}
	switch err := gitx.VerifyAndPin(ctx, repo, f.Name(), run.ID, run.CommitSHA); {
	case errors.Is(err, gitx.ErrNeedFull):
		return errorf(http.StatusConflict, wire.CodeNeedFull, "bundle prerequisites missing: send a full bundle")
	case errors.Is(err, gitx.ErrWrongCommit):
		return errorf(http.StatusUnprocessableEntity, wire.CodeWrongCommit, "bundle does not carry commit %s", run.CommitSHA)
	case err != nil:
		return errorf(http.StatusBadRequest, wire.CodeInvalid, "bundle rejected: %s", h.scrubText(err.Error()))
	}
	return h.readyErr(h.makeReady(ctx, d.Run))
}

func (h *Hub) readyErr(err error) error {
	if errors.Is(err, store.ErrStale) {
		return errorf(http.StatusConflict, wire.CodeStale, "run is no longer pending")
	}
	return err
}

// makeReady reads the manifest from the pinned commit, expands the target,
// computes every leg's hashes and commits MarkSourceReady, or fails the run
// with `manifest`. A git error leaves the run pending: a repeated PUT or the
// next start retries. The caller holds the project lock.
func (h *Hub) makeReady(ctx context.Context, run store.Run) error {
	ready, merr, err := h.readSource(ctx, run)
	if err != nil {
		return err
	}
	if merr != nil {
		err = h.db.FailSource(ctx, run.ID, wire.RunErrorManifest, h.scrubText(merr.Error()), h.clock.Now())
	} else {
		err = h.db.MarkSourceReady(ctx, run.ID, ready)
	}
	if err == nil {
		h.notify()
	}
	return err
}

func (h *Hub) readSource(ctx context.Context, run store.Run) (store.SourceReady, error, error) {
	repo, commit := h.repo(run.Project), run.CommitSHA
	var none store.SourceReady
	data, err := gitx.Show(ctx, repo, commit, manifestPath)
	if errors.Is(err, fs.ErrNotExist) {
		return none, fmt.Errorf("%s not found in commit %s", manifestPath, commit), nil
	}
	if err != nil {
		return none, nil, err
	}
	m, err := manifest.Parse(data)
	if err != nil {
		return none, err, nil
	}
	if m.Project != run.Project {
		return none, fmt.Errorf("manifest project %q, submitted as %q", m.Project, run.Project), nil
	}
	jobs, err := m.Expand(run.Target)
	if err != nil {
		return none, err, nil
	}
	for _, j := range jobs {
		for _, name := range j.Secrets {
			if _, ok := h.cfg.Secrets[name]; !ok {
				return none, fmt.Errorf("jobs.%s.secrets: %q is not defined in the hub config", j.Name, name), nil
			}
		}
	}
	tree, err := gitx.TreeHash(ctx, repo, commit, nil, nil)
	if err != nil {
		return none, nil, err
	}
	ready := store.SourceReady{TreeSHA: tree, Now: h.clock.Now(),
		Supersede: run.Branch != "" && !run.Flags.NoSupersede && !ignored(m.Supersede.BranchesIgnore, run.Branch)}
	for _, j := range jobs {
		scoped := tree
		if len(j.Paths) > 0 || len(j.PathsIgnore) > 0 {
			if scoped, err = gitx.TreeHash(ctx, repo, commit, j.Paths, j.PathsIgnore); err != nil {
				return none, nil, err
			}
			// A Dockerfile change must invalidate the result cache even when
			// paths or paths_ignore exclude the Dockerfile path (R6-7).
			if j.Container != nil && j.Container.Dockerfile != "" {
				dfHash, err := gitx.TreeHash(ctx, repo, commit, []string{j.Container.Dockerfile}, nil)
				if err != nil {
					return none, nil, err
				}
				scoped = scoped + "+df:" + dfHash
			}
		}
		ready.Legs = append(ready.Legs, store.NewLeg{ID: h.newID(), Job: j, After: j.After, Cacheable: manifest.Cacheable(j),
			InputHash: manifest.InputHash(run.Project, j.Name, manifest.JobHash(j), scoped)})
	}
	return ready, nil, nil
}

func ignored(globs []string, branch string) bool {
	for _, g := range globs {
		if ok, _ := doublestar.Match(g, branch); ok {
			return true
		}
	}
	return false
}

// recoverSources is the startup half of §5.3 step 4: a pending run whose
// commit the hub already holds (a crash between fetch and commit) is pinned
// and made ready. sourceSweep expires the rest.
func (h *Hub) recoverSources(ctx context.Context) {
	runs, err := h.db.PendingRuns(ctx)
	if err != nil {
		h.logf("hub: pending runs: %v", err)
		return
	}
	for _, run := range runs {
		unlock := h.lockProject(run.Project)
		if _, err := h.pinPresent(ctx, run); err != nil {
			h.logf("hub: run %s: recover source: %s", run.ID, h.scrubText(err.Error()))
		}
		unlock()
	}
}

// sourceSweep errors runs pending for sourceTimeout (§5.3 step 4). It wakes
// at the earliest such deadline and after each new pending run.
func (h *Hub) sourceSweep(ctx context.Context) {
	for {
		now := h.clock.Now()
		next := now.Add(time.Second) // after a read error
		if runs, err := h.db.PendingRuns(ctx); err == nil {
			next = time.Time{}
			for _, run := range runs {
				if at := run.CreatedAt.Add(sourceTimeout); now.Before(at) {
					if next.IsZero() || at.Before(next) {
						next = at
					}
				} else {
					h.commit("source timeout "+run.ID, h.db.FailSource(ctx, run.ID, wire.RunErrorSourceTimeout, "", now))
				}
			}
		}
		var timer <-chan time.Time
		if !next.IsZero() {
			timer = h.clock.After(next.Sub(now))
		}
		select {
		case <-ctx.Done():
			return
		case <-h.srcWake:
		case <-timer:
		}
	}
}
