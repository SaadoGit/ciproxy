package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/SaadoGit/ciproxy/internal/gitx"
	"github.com/SaadoGit/ciproxy/internal/provider"
	"github.com/SaadoGit/ciproxy/internal/router"
	"github.com/SaadoGit/ciproxy/internal/secretscan"
	"github.com/SaadoGit/ciproxy/internal/store"
	"github.com/SaadoGit/ciproxy/internal/wire"
)

// Remote refs for hosted providers (§5.4). The scheduler decides each hosted
// provider's Source from runs.remote_json and, when it is Satisfiable,
// requests a source task; the task runs on its own goroutine (I2, W5), does
// its git and network IO outside any transaction, and records what it found.
// The janitor deletes only the refs remote_refs says this hub created, only
// while they still point at the recorded commit (I7).

// push_block codes (runs.remote_json). A preflight or rejection code is
// followed by ": " and a detail that names paths and rules, never a value.
const (
	blockNoRemote  = "no_remote" // the project has no remote: nothing to verify or publish
	blockNoOptIn   = "no_opt_in" // remote.ephemeral_refs is off
	blockPreflight = "preflight"
	blockRejected  = "push_rejected"
	blockMoved     = "ref_moved" // the owned ref holds another commit: the hub leaves it alone
	// blockRemoteError: the remote cannot be used for this run: a definite
	// error (credential unresolvable or refused, URL refused, git too old) or
	// sourceTries transient ones in a row (timeouts included).
	blockRemoteError = "remote_error"
)

const (
	preflightMaxCommits = 200
	preflightMaxBytes   = 256 << 20
	sourceRetryPause    = 30 * time.Second
	sourceTries         = 3
	maxListedHits       = 5
)

// sourceState is the §4.3 Source filter for a provider needing need. A
// facts-less run ({}) is Satisfiable: the source task decides. A task for a
// need ends with that need met or push_block set: on success, on a definite
// error at once, and after sourceTries transient errors in a row
// (remote_error). So a run never waits on a broken remote, and a worker can
// take the leg (§5.4 Blocked).
func sourceState(need provider.RefNeed, run store.Run) router.Source {
	if need == provider.RefNone {
		return router.Satisfied // a bundle provider: legs exist only for pinned commits (I4)
	}
	f := store.RemoteFactsOf(run)
	switch {
	case satisfies(need, f):
		return router.Satisfied
	case f.PushBlock != "":
		return router.Blocked
	}
	return router.Satisfiable
}

// reachable: a RefReachable provider can build the commit. Without a remote
// in config the hub has nothing to check against and leaves reachability to
// the operator: the provider checks out by SHA, so a missing commit fails
// that build and can never build another commit.
func reachable(f store.RemoteFacts) bool {
	return f.Reachable || f.Tip != "" || f.Owned != "" || f.PushBlock == blockNoRemote
}

// dispatchRef is DispatchRequest.Ref for a provider needing need: the user
// tip for RefTip (the stub guards the SHA), else the hub-owned branch; "" for
// RefNone and RefReachable.
func dispatchRef(need provider.RefNeed, f store.RemoteFacts) string {
	switch need {
	case provider.RefNone, provider.RefReachable:
		return ""
	case provider.RefTip:
		if f.Tip != "" {
			return f.Tip
		}
	}
	return f.Owned // RefOwnedTip, and any stricter need a later adapter declares
}

// satisfies reports whether f already gives need what it asks for.
func satisfies(need provider.RefNeed, f store.RemoteFacts) bool {
	return dispatchRef(need, f) != "" || (need == provider.RefReachable && reachable(f))
}

func sourceKey(runID string) string { return "source/" + runID }

// noRemoteFacts are the facts of every run of a project without a remote.
// They follow from config alone, so they are derived, never stored.
var noRemoteFacts, _ = json.Marshal(store.RemoteFacts{PushBlock: blockNoRemote})

// ensureSource is the scheduler's "request source ensure" (§4.3). For a
// project without a remote it returns the run with the facts config implies
// and true, so the scheduler ranks the leg again at once: no IO, no commit.
// Otherwise it starts the run's source task for providerID's need unless one
// is already running, and returns false. A task that failed keeps its slot
// for sourceRetryPause, so a broken remote is not retried in a tight loop.
func (h *Hub) ensureSource(run store.Run, providerID string) (store.Run, bool) {
	if h.cfg.Projects[run.Project].Remote.URL == "" {
		run.RemoteJSON = noRemoteFacts
		return run, true
	}
	info, _ := h.providerInfo(providerID)
	need, key := info.Ref, sourceKey(run.ID)
	h.attMu.Lock()
	defer h.attMu.Unlock()
	if h.running[key] { // the attempt table also holds source tasks, keyed apart
		return run, false
	}
	h.running[key] = true
	h.wg.Add(1)
	go func() {
		defer h.wg.Done()
		for try := 1; ; try++ {
			err := h.sourceTask(h.ctx, run.ID, need)
			if err == nil || h.ctx.Err() != nil {
				break
			}
			var se *sourceError
			definite := errors.As(err, &se) && se.definite
			h.logf("hub: run %s: source (try %d of %d): %s", run.ID, try, sourceTries, h.scrubText(err.Error()))
			if definite || try == sourceTries {
				h.blockSource(h.ctx, run.ID, err)
				break
			}
			if !h.sleep(h.ctx, sourceRetryPause) {
				break
			}
		}
		h.attMu.Lock()
		delete(h.running, key)
		h.attMu.Unlock()
		signal(h.wake)
	}()
	return run, false
}

// sourceError is a scrubbed remote failure that says whether a retry can help.
type sourceError struct {
	msg      string
	definite bool
}

func (e *sourceError) Error() string { return e.msg }

// remoteFailure scrubs a remote error (I8) and keeps its class.
func (h *Hub) remoteFailure(err error, token string) error {
	return &sourceError{msg: h.scrubRemote(err, token),
		definite: errors.Is(err, gitx.ErrRemoteSetup) || errors.Is(err, gitx.ErrRemoteAuth)}
}

// blockSource records push_block remote_error for the run, keeping its other
// facts, so the providers that need the remote leave its candidates.
func (h *Hub) blockSource(ctx context.Context, runID string, cause error) {
	d, err := h.db.GetRun(ctx, runID)
	if err != nil {
		h.logf("hub: run %s: source: %v", runID, err)
		return
	}
	f := store.RemoteFactsOf(d.Run)
	if f.PushBlock != "" {
		return
	}
	f.PushBlock = blockRemoteError + ": " + h.scrubText(cause.Error())
	h.commit("remote facts "+runID, h.db.RecordRemote(ctx, runID, f))
}

func (h *Hub) sourceBusy(runID string) bool {
	h.attMu.Lock()
	defer h.attMu.Unlock()
	return h.running[sourceKey(runID)]
}

// remoteFor returns the project's remote URL and resolved publication token;
// url "" means no remote is configured.
func (h *Hub) remoteFor(project string) (url, token string, err error) {
	p := h.cfg.Projects[project]
	if p.Remote.URL == "" || p.Remote.Token == "" {
		return p.Remote.URL, "", nil
	}
	token, err = h.cfg.Resolve(p.Remote.Token) // its error names the ref's source, never the value
	if err != nil {
		return "", "", fmt.Errorf("projects.%s.remote.token: %w", project, err)
	}
	return p.Remote.URL, token, nil
}

// scrubRemote makes error text safe to log or store: the hub redactor plus
// the publication token (I8).
func (h *Hub) scrubRemote(err error, token string) string {
	msg := err.Error()
	if token != "" {
		msg = strings.ReplaceAll(msg, token, "***")
	}
	return h.scrubText(msg)
}

// sourceTask is §5.4 for one run and one need: fetch, reachability, tip, then
// a hub-owned branch when nothing else serves. It records its facts with
// RecordRemote; an error leaves them unchanged for a later retry. It never
// runs on the scheduler goroutine.
func (h *Hub) sourceTask(ctx context.Context, runID string, need provider.RefNeed) error {
	d, err := h.db.GetRun(ctx, runID)
	if err != nil {
		return err
	}
	run := d.Run
	if run.State != wire.RunActive {
		return nil
	}
	f := store.RemoteFactsOf(run)
	if satisfies(need, f) || f.PushBlock != "" {
		return nil
	}
	url, token, err := h.remoteFor(run.Project)
	if err != nil {
		return &sourceError{msg: h.scrubText(err.Error()), definite: true}
	}
	if url == "" {
		return nil // ensureSource derives these runs' facts from config
	}
	record := func(f store.RemoteFacts) error {
		if err := h.db.RecordRemote(ctx, runID, f); err != nil && !errors.Is(err, store.ErrStale) {
			return err // ErrStale: the run ended meanwhile; nothing to publish for it
		}
		h.notify()
		return nil
	}
	repo, sha := h.repo(run.Project), run.CommitSHA
	unlock := h.lockProject(run.Project) // the fetch writes refs/remotes/origin/*
	err = gitx.FetchHeads(ctx, repo, url, token)
	unlock()
	if err != nil {
		return h.remoteFailure(err, token)
	}
	if f.Reachable, err = gitx.Reachable(ctx, repo, sha); err != nil {
		return err
	}
	if f.Tip, err = gitx.TipBranch(ctx, repo, sha); err != nil {
		return err
	}
	if satisfies(need, f) {
		return record(f)
	}
	if !h.cfg.Projects[run.Project].Remote.EphemeralRefs {
		f.PushBlock = blockNoOptIn
		return record(f)
	}
	owned, block, err := h.publish(ctx, run, url, token)
	if err != nil {
		return h.remoteFailure(err, token)
	}
	f.Owned, f.PushBlock = owned, block
	return record(f)
}

// publish makes the run's hub-owned branch exist at its commit (§5.4
// Preflight, Push) and returns its name, or a push_block code. The intent row
// is committed before the first push; a push whose outcome is unknown is
// settled by asking the remote: at the commit ⇒ pushed, absent ⇒ pushed again
// (on the retry), anything else ⇒ moved and left alone.
func (h *Hub) publish(ctx context.Context, run store.Run, url, token string) (owned, block string, err error) {
	ref, sha, repo := gitx.OwnedPrefix+run.ID, run.CommitSHA, h.repo(run.Project)
	branch := strings.TrimPrefix(ref, "refs/heads/")
	row, err := h.db.RemoteRef(ctx, run.ID)
	resumed := err == nil
	switch {
	case errors.Is(err, store.ErrNotFound):
		if !run.Flags.SkipPreflight {
			if block, err := h.preflight(ctx, repo, sha); err != nil || block != "" {
				return "", block, err
			}
		}
		if err := h.db.InsertRefIntent(ctx, run.ID, ref, sha, h.clock.Now()); err != nil {
			return "", "", err
		}
		row = store.RemoteRef{RunID: run.ID, Ref: ref, SHA: sha, State: store.RefIntent}
	case err != nil:
		return "", "", err
	}
	switch row.State {
	case store.RefPushed:
		return branch, "", nil // pushed before a crash: only the facts were missing
	case store.RefIntent:
	default: // moved, or (impossible for an active run) deleting or deleted
		return "", blockMoved, nil
	}
	pushed := func() (string, string, error) { return branch, "", h.db.MarkRefPushed(ctx, run.ID) }
	moved := func(code string) (string, string, error) { return "", code, h.db.MarkRefMoved(ctx, run.ID) }

	var perr error
	if resumed { // an earlier push may have landed
		perr = errors.New("gitx: earlier push outcome unknown")
	} else if perr = gitx.PushCreate(ctx, repo, url, token, sha, ref); perr == nil {
		return pushed()
	}
	tip, err := gitx.RemoteTip(ctx, repo, url, token, ref)
	switch {
	case err != nil:
		return "", "", errors.Join(perr, err)
	case tip == sha:
		return pushed()
	case tip != "":
		return moved(blockMoved)
	case errors.Is(perr, gitx.ErrRefRejected):
		return moved(blockRejected + ": " + h.scrubRemote(perr, token))
	case resumed:
		if perr = gitx.PushCreate(ctx, repo, url, token, sha, ref); perr == nil {
			return pushed()
		}
		if errors.Is(perr, gitx.ErrRefRejected) {
			return moved(blockRejected + ": " + h.scrubRemote(perr, token))
		}
	}
	return "", "", perr // absent and ambiguous: the retry asks the remote again
}

// preflight is the §5.4 Preflight over what pushing sha would publish: "" when
// clean, else a push_block that names paths and rules, never a value.
func (h *Hub) preflight(ctx context.Context, repo, sha string) (string, error) {
	n, err := gitx.CountUnpublished(ctx, repo, sha) // the cap comes before any object walk
	if err != nil {
		return "", err
	}
	if n > preflightMaxCommits {
		return fmt.Sprintf("%s: %d unpublished commits (more than %d)", blockPreflight, n, preflightMaxCommits), nil
	}
	u, err := gitx.NewObjects(ctx, repo, sha)
	if err != nil {
		return "", err
	}
	if u.BlobBytes > preflightMaxBytes {
		return fmt.Sprintf("%s: %d MB of new blobs (more than %d MB)", blockPreflight, u.BlobBytes>>20, preflightMaxBytes>>20), nil
	}
	commits, err := gitx.UnpublishedCommits(ctx, repo, sha)
	if err != nil {
		return "", err
	}
	values, err := h.scanValues()
	if err != nil {
		return blockPreflight + ": " + h.scrubText(err.Error()), nil // a value it cannot check for is a value it cannot rule out
	}
	sc := secretscan.New(values)
	var hits []secretscan.Hit
	for _, c := range commits { // messages are published with their commits
		for _, hit := range sc.Content("commit "+c.SHA[:12], []byte(c.Message)) {
			hits = append(hits, secretscan.Hit{Path: hit.Path, Rule: "commit-message:" + hit.Rule})
		}
	}
	for _, p := range u.Paths {
		if hit, ok := secretscan.Filename(p); ok {
			hits = append(hits, hit)
		}
	}
	if err := gitx.ReadBlobs(ctx, repo, u.Blobs, func(b gitx.Blob, data []byte) error {
		hits = append(hits, sc.Content(b.Path, data)...)
		return nil
	}); err != nil {
		return "", err
	}
	if len(hits) == 0 {
		return "", nil
	}
	var parts []string
	for i, hit := range hits {
		if i == maxListedHits {
			parts = append(parts, fmt.Sprintf("and %d more", len(hits)-i))
			break
		}
		parts = append(parts, hit.Rule+" in "+hit.Path)
	}
	return blockPreflight + ": " + strings.Join(parts, "; "), nil
}

// scanValues resolves every credential the hub holds, keyed by where it is
// configured: hub-held secrets, provider tokens and private keys,
// publication tokens and client tokens (§5.4 "every configured secret and
// provider token"). App Store Connect key and issuer IDs are identifiers,
// commonly committed, and are not scanned for.
func (h *Hub) scanValues() (map[string]string, error) {
	out := map[string]string{}
	add := func(name, ref string) error {
		if ref == "" {
			return nil
		}
		v, err := h.cfg.Resolve(ref)
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		out[name] = v
		return nil
	}
	var errs []error
	for _, name := range sortedKeys(h.cfg.Secrets) {
		errs = append(errs, add("secrets."+name, h.cfg.Secrets[name].Source))
	}
	for _, p := range h.cfg.Providers {
		for field, ref := range map[string]string{"token": p.Token, "private_key": p.PrivateKey} {
			errs = append(errs, add("providers."+p.ID+"."+field, ref))
		}
	}
	for _, name := range sortedKeys(h.cfg.Projects) {
		errs = append(errs, add("projects."+name+".remote.token", h.cfg.Projects[name].Remote.Token))
	}
	for _, c := range h.cfg.Hub.Clients {
		errs = append(errs, add("hub.clients."+c.Name+".token", c.Token))
	}
	for i, v := range append(h.opt.clientTokens(), h.opt.Redact...) {
		out[fmt.Sprintf("hub credential %d", i+1)] = v
	}
	return out, errors.Join(errs...)
}

// sweepRemoteRefs is the remote half of the janitor (§5.4 Janitor): over
// remote_refs rows only, it settles intent rows of finished runs, deletes the
// pushed refs of runs that qualify and resumes interrupted deletions. It
// never lists or sweeps the _ciproxy/ namespace: another hub may share it.
func (h *Hub) sweepRemoteRefs(ctx context.Context) {
	rows, err := h.db.RemoteRefsIn(ctx, store.RefIntent, store.RefPushed, store.RefDeleting)
	if err != nil {
		if ctx.Err() == nil {
			h.logf("hub: janitor: remote refs: %v", err)
		}
		return
	}
	for _, row := range rows {
		if ctx.Err() != nil {
			return
		}
		if h.sourceBusy(row.RunID) {
			continue // its source task owns the row until it ends
		}
		d, err := h.db.GetRun(ctx, row.RunID)
		if err != nil || d.Run.State == wire.RunActive {
			continue // a live run's ref is the source task's; BeginRefDelete would refuse anyway
		}
		url, token, err := h.remoteFor(d.Run.Project)
		if err == nil && url == "" {
			err = errors.New("the project no longer has a remote")
		}
		if err == nil {
			err = h.cleanRef(ctx, d.Run.Project, row, url, token)
		}
		if err != nil && ctx.Err() == nil {
			h.logf("hub: janitor: run %s: ref %s: %s", row.RunID, row.Ref, h.scrubRemote(err, token))
		}
	}
}

// cleanRef moves one owned row of a finished run towards deleted or moved.
// Every remote write is leased at the recorded commit (I7).
func (h *Hub) cleanRef(ctx context.Context, project string, row store.RemoteRef, url, token string) error {
	repo := h.repo(project)
	if row.State == store.RefIntent { // the run ended with its push unsettled
		tip, err := gitx.RemoteTip(ctx, repo, url, token, row.Ref)
		switch {
		case err != nil:
			return err
		case tip != row.SHA:
			return h.db.MarkRefMoved(ctx, row.RunID) // absent or another commit: nothing of ours to delete
		}
		if err := h.db.MarkRefPushed(ctx, row.RunID); err != nil {
			return err
		}
		row.State = store.RefPushed
	}
	if row.State == store.RefPushed {
		switch err := h.db.BeginRefDelete(ctx, row.RunID, h.clock.Now()); {
		case errors.Is(err, store.ErrStale):
			return nil // an attempt still runs or its output is not collected yet
		case err != nil:
			return err
		}
	}
	derr := gitx.DeleteIfAt(ctx, repo, url, token, row.Ref, row.SHA)
	if derr == nil {
		return h.db.MarkRefDeleted(ctx, row.RunID, h.clock.Now())
	}
	tip, err := gitx.RemoteTip(ctx, repo, url, token, row.Ref)
	switch {
	case err != nil:
		return errors.Join(derr, err) // stays deleting: the next sweep resumes it
	case tip == "":
		return h.db.MarkRefDeleted(ctx, row.RunID, h.clock.Now()) // gone: an earlier delete landed
	case tip == row.SHA:
		return derr // still ours: the next sweep tries again
	}
	return h.db.MarkRefMoved(ctx, row.RunID) // someone moved it: left alone
}
