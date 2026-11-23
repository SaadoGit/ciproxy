package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/ciproxy/ciproxy/internal/fsstore"
	"github.com/ciproxy/ciproxy/internal/gitx"
	"github.com/ciproxy/ciproxy/internal/scrub"
	"github.com/ciproxy/ciproxy/internal/store"
	"github.com/ciproxy/ciproxy/internal/wire"
)

const (
	maxLogChunk   = 8 << 20
	maxResultBody = 64 << 10
	maxHaves      = 256
)

// caller is an authenticated lease request: the worker's provider, the
// session it claims, and the attempt it names, which belongs to that
// provider and was read once the session was confirmed current.
type caller struct {
	pid   string
	epoch int64
	d     store.AttemptDetail
}

func (c caller) fence() store.LeaseFence {
	return store.LeaseFence{AttemptID: c.d.Attempt.ID, ProviderID: c.pid, Epoch: c.epoch}
}

// holds reports whether the caller's session holds the attempt live.
func (c caller) holds(a store.Attempt) bool { return a.Live() && a.SessionEpoch == c.epoch }

// authorize is the fence every lease route shares (§5.1): a worker token,
// the current session epoch in X-Ciproxy-Session, and an attempt of the
// token's own provider. A missing or unknown token is 401; anything else is
// 409 stale, which tells a foreign worker nothing about the lease.
func (s *Server) authorize(w http.ResponseWriter, r *http.Request) (caller, bool) {
	pid, ok := s.auth(r)
	if !ok {
		unauthorized(w)
		return caller{}, false
	}
	epoch, err := strconv.ParseInt(r.Header.Get(wire.HeaderSession), 10, 64)
	if err != nil || epoch <= 0 {
		staleErr(w, "missing or invalid session")
		return caller{}, false
	}
	ctx := r.Context()
	d, err := s.opt.DB.GetAttempt(ctx, r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) || (err == nil && d.Attempt.ProviderID != pid) {
		staleErr(w, "no such lease")
		return caller{}, false
	}
	if err != nil {
		s.fail(w, r, "store", err)
		return caller{}, false
	}
	wk, err := s.opt.DB.GetWorker(ctx, pid)
	if errors.Is(err, store.ErrNotFound) || (err == nil && wk.SessionEpoch != epoch) {
		staleErr(w, "session is not current")
		return caller{}, false
	}
	if err != nil {
		s.fail(w, r, "store", err)
		return caller{}, false
	}
	return caller{pid: pid, epoch: epoch, d: d}, true
}

// handleBundle is GET /v1/leases/{id}/bundle?have=SHA… (§5.3 step 6).
func (s *Server) handleBundle(w http.ResponseWriter, r *http.Request) {
	c, ok := s.authorize(w, r)
	if !ok {
		return
	}
	if !c.holds(c.d.Attempt) {
		staleErr(w, "lease is not live for this session")
		return
	}
	have := r.URL.Query()["have"]
	if len(have) > maxHaves {
		have = have[len(have)-maxHaves:]
	}
	repo := c.d.Run.Project + ".git"
	if !filepath.IsLocal(repo) || filepath.Base(repo) != repo {
		s.fail(w, r, "project name is not a plain repository name", nil)
		return
	}
	path, err := gitx.LeaseBundle(r.Context(), filepath.Join(s.opt.ReposDir, repo), c.d.Run.ID, have)
	if err != nil {
		s.fail(w, r, "bundle", err)
		return
	}
	defer os.Remove(path)
	f, err := os.Open(path)
	if err != nil {
		s.fail(w, r, "bundle", err)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	if fi, err := f.Stat(); err == nil {
		w.Header().Set("Content-Length", strconv.FormatInt(fi.Size(), 10))
	}
	_, _ = io.Copy(w, f)
}

// handleLogs is POST /v1/leases/{id}/logs?offset=N (§5.5). The body is raw
// log bytes at raw offset N. complete=1 marks the rest of the worker's spool:
// the redactor's held-back tail is flushed and log_complete set, which is
// how the final bytes the hub withheld as a possible secret prefix arrive.
// The answer is always the acknowledged raw offset: 200 LogAck, or 409
// wrong_offset carrying it.
func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	c, ok := s.authorize(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	at, err := strconv.ParseInt(q.Get("offset"), 10, 64)
	if err != nil || at < 0 {
		writeErr(w, http.StatusBadRequest, wire.CodeInvalid, "offset must be a non-negative integer")
		return
	}
	complete := q.Get("complete") == "1" || q.Get("complete") == "true"
	chunk, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxLogChunk))
	if err != nil {
		writeErr(w, http.StatusRequestEntityTooLarge, wire.CodeTooLarge, "log chunk too large")
		return
	}
	if !c.holds(c.d.Attempt) {
		staleErr(w, "lease is not live for this session")
		return
	}
	red, err := s.redactor(c.d)
	if err != nil {
		s.fail(w, r, "secret resolution failed", nil)
		return
	}

	s.logMu.Lock()
	defer s.logMu.Unlock()
	ack, status, err := s.appendLog(r.Context(), c, at, chunk, complete, red)
	switch {
	case err != nil:
		s.fail(w, r, "log", err)
	case status == http.StatusOK:
		writeJSON(w, http.StatusOK, wire.LogAck{RawOffset: ack})
	case status == http.StatusConflict && ack >= 0:
		writeJSON(w, http.StatusConflict, wire.ErrorBody{Code: wire.CodeWrongOffset,
			Message: "post from the acknowledged offset", RawOffset: &ack})
	default:
		staleErr(w, "lease is not live for this session")
	}
}

// appendLog applies one chunk and commits both cursors. It returns the
// acknowledged offset with 200, the cursor with 409 (wrong offset), or -1
// with 409 when the lease is no longer the caller's. The caller holds logMu.
func (s *Server) appendLog(ctx context.Context, c caller, at int64, chunk []byte, complete bool, red *scrub.Redactor) (int64, int, error) {
	d, err := s.opt.DB.GetAttempt(ctx, c.d.Attempt.ID) // fresh cursors, read under logMu
	if err != nil {
		return 0, 0, err
	}
	a := d.Attempt
	if !c.holds(a) {
		return -1, http.StatusConflict, nil
	}
	if a.LogComplete { // closed: only a replay of the final post is acknowledged
		if at == a.RawInputOffset && len(chunk) == 0 {
			return a.RawInputOffset, http.StatusOK, nil
		}
		return a.RawInputOffset, http.StatusConflict, nil
	}
	cur := fsstore.LogCursors{RawOffset: a.RawInputOffset, PublicBytes: a.PublicLogBytes}
	res, err := s.opt.Files.ApplyChunk(a.ID, cur, at, chunk, complete, red)
	if err != nil {
		return 0, 0, err
	}
	if !res.Accepted {
		return res.NewRawOffset, http.StatusConflict, nil
	}
	err = s.opt.DB.AcceptLog(ctx, store.LogAppend{Fence: c.fence(), RawOffset: at,
		NewRawOffset: res.NewRawOffset, NewPublicBytes: res.NewPublicBytes, Complete: complete})
	if errors.Is(err, store.ErrStale) {
		// The lease ended between the read and the commit; the file is
		// healed back to the committed length by the next ApplyChunk.
		return -1, http.StatusConflict, nil
	}
	if err != nil {
		return 0, 0, err
	}
	s.changed()
	return res.NewRawOffset, http.StatusOK, nil
}

// redactor is the hub's log sink filter for one attempt: the hub-held
// credentials and the job's own secrets again (§5.5, §6.3). The secrets are
// resolved for this call only, once per log post; a resolver with costly
// refs (cmd:) is the caller's to cache.
func (s *Server) redactor(d store.AttemptDetail) (*scrub.Redactor, error) {
	values := append([]string{}, s.opt.Redact...)
	for _, n := range d.Leg.JobSpec.Secrets {
		v, err := s.opt.Secret(n)
		if err != nil {
			return nil, fmt.Errorf("worker: secret %s could not be resolved", n)
		}
		values = append(values, v)
	}
	return scrub.New(values...)
}

// handleArtifact is PUT /v1/leases/{id}/artifacts/{path...} (§5.6): the body
// becomes artifacts/<attempt>/<path>, confined by os.Root and capped.
func (s *Server) handleArtifact(w http.ResponseWriter, r *http.Request) {
	c, ok := s.authorize(w, r)
	if !ok {
		return
	}
	if !c.holds(c.d.Attempt) {
		staleErr(w, "lease is not live for this session")
		return
	}
	rel := r.PathValue("path")
	if rel == wire.ResultFile {
		writeErr(w, http.StatusBadRequest, wire.CodeInvalid, "the result is posted on the result route")
		return
	}
	_, err := s.opt.Files.PutArtifact(c.d.Attempt.ID, rel, r.Body)
	switch {
	case err == nil:
	case errors.Is(err, fsstore.ErrUnsafePath), errors.Is(err, fsstore.ErrBadID):
		writeErr(w, http.StatusBadRequest, wire.CodeInvalid, "artifact path must be a clean relative path")
		return
	case errors.Is(err, fsstore.ErrTooLarge), errors.Is(err, fsstore.ErrTooMany):
		writeErr(w, http.StatusRequestEntityTooLarge, wire.CodeTooLarge, err.Error())
		return
	default:
		s.fail(w, r, "artifact", err)
		return
	}
	// The upload may have outlasted the lease: a result (or an expiry)
	// finalized the attempt while the body streamed. A file written after
	// the attempt is final must not join its artifacts, so it is removed.
	d, err := s.opt.DB.GetAttempt(r.Context(), c.d.Attempt.ID)
	if err != nil {
		s.fail(w, r, "store", err)
		return
	}
	if !c.holds(d.Attempt) {
		if err := s.removeArtifact(c.d.Attempt.ID, rel); err != nil {
			s.fail(w, r, "artifact", err)
			return
		}
		staleErr(w, "lease ended during the upload")
		return
	}
	s.changed()
	w.WriteHeader(http.StatusNoContent)
}

// errDiscard aborts a write on purpose.
var errDiscard = errors.New("worker: upload discarded")

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errDiscard }

// removeArtifact deletes one uploaded file. fsstore has no single-file
// removal; it does remove the file of any PutArtifact that fails, so a put of
// the same name whose body fails at once removes it, through the same
// os.Root confinement as every other artifact write.
func (s *Server) removeArtifact(attempt, rel string) error {
	_, err := s.opt.Files.PutArtifact(attempt, rel, failingReader{})
	if errors.Is(err, errDiscard) {
		return nil
	}
	if err == nil {
		return errors.New("worker: an artifact removal wrote a file")
	}
	return err
}

// handleResult is POST /v1/leases/{id}/result: the typed result of §3.2. It
// closes the log, then finalizes the attempt; the hub's attempt runner sees
// the terminal Poll and its own finalize is stale. A repeat from the same
// session after the attempt is final answers 200 and changes nothing; a
// result from another session, or for an attempt that ended otherwise, is
// fenced with 409 and recorded on a lost attempt (§4.2 last bullet).
func (s *Server) handleResult(w http.ResponseWriter, r *http.Request) {
	c, ok := s.authorizeResult(w, r)
	if !ok {
		return
	}
	var res wire.Result
	if !decode(w, r, maxResultBody, &res) {
		return
	}
	if res.V != wire.ResultVersion || !knownOutcome(res.Outcome) {
		writeErr(w, http.StatusBadRequest, wire.CodeInvalid, "unknown result version or outcome")
		return
	}
	if c.epoch == 0 || !c.holds(c.d.Attempt) {
		s.fenceResult(w, r, c, res)
		return
	}

	d, held, err := s.closeLog(r.Context(), c)
	if err != nil {
		s.fail(w, r, "log", err)
		return
	}
	if !held {
		s.refetchAndFence(w, r, c, res)
		return
	}

	// The outcome is mapped from the snapshot closeLog read, so a cancel
	// requested since authorization is seen.
	now := s.now()
	err = s.opt.DB.FinalizeAttempt(r.Context(), s.finalizeFor(d, res, now))
	if errors.Is(err, store.ErrStale) {
		s.refetchAndFence(w, r, c, res)
		return
	}
	if err != nil {
		s.fail(w, r, "store", err)
		return
	}
	s.changed()
	writeJSON(w, http.StatusOK, struct{}{})
}

// authorizeResult is authorize for the result route, which must still see
// the attempt when the session is no longer current: a stale result is
// recorded on its lost attempt. epoch is 0 when the caller's session is not
// the worker's current one.
func (s *Server) authorizeResult(w http.ResponseWriter, r *http.Request) (caller, bool) {
	pid, ok := s.auth(r)
	if !ok {
		unauthorized(w)
		return caller{}, false
	}
	ctx := r.Context()
	d, err := s.opt.DB.GetAttempt(ctx, r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) || (err == nil && d.Attempt.ProviderID != pid) {
		staleErr(w, "no such lease")
		return caller{}, false
	}
	if err != nil {
		s.fail(w, r, "store", err)
		return caller{}, false
	}
	epoch, err := strconv.ParseInt(r.Header.Get(wire.HeaderSession), 10, 64)
	if err != nil || epoch <= 0 {
		epoch = 0
	}
	wk, err := s.opt.DB.GetWorker(ctx, pid)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.fail(w, r, "store", err)
		return caller{}, false
	}
	c := caller{pid: pid, epoch: epoch, d: d}
	if err != nil || wk.SessionEpoch != epoch {
		c.epoch = 0
	}
	return c, true
}

// closeLog sets log_complete at the committed cursor (§5.5: the result POST
// closes the log) and returns the attempt as read under logMu. The hub keeps
// no redactor between posts, so there is no tail to flush here: bytes it
// withheld as a possible secret prefix arrive with the worker's complete=1
// log post, and a worker that skipped it loses that tail, never more. No byte
// is fed, so no secret needs resolving and a failing resolver cannot block
// the result. held is false when the caller's session no longer holds the
// lease.
func (s *Server) closeLog(ctx context.Context, c caller) (store.AttemptDetail, bool, error) {
	s.logMu.Lock()
	defer s.logMu.Unlock()
	d, err := s.opt.DB.GetAttempt(ctx, c.d.Attempt.ID)
	if err != nil {
		return d, false, err
	}
	if !c.holds(d.Attempt) {
		return d, false, nil
	}
	if d.Attempt.LogComplete {
		return d, true, nil
	}
	passThrough, err := scrub.New()
	if err != nil {
		return d, false, err
	}
	_, status, err := s.appendLog(ctx, c, d.Attempt.RawInputOffset, nil, true, passThrough)
	return d, status == http.StatusOK, err
}

// refetchAndFence re-reads the attempt after a guard failed and answers as
// fenceResult does.
func (s *Server) refetchAndFence(w http.ResponseWriter, r *http.Request, c caller, res wire.Result) {
	d, err := s.opt.DB.GetAttempt(r.Context(), c.d.Attempt.ID)
	if err != nil {
		s.fail(w, r, "store", err)
		return
	}
	c.d = d
	s.fenceResult(w, r, c, res)
}

// fenceResult answers a result for an attempt the caller's session does not
// hold live: 200 when this session already finalized it (a lost reply), else
// 409, recording the stale result on a lost attempt.
func (s *Server) fenceResult(w http.ResponseWriter, r *http.Request, c caller, res wire.Result) {
	a := c.d.Attempt
	if c.epoch != 0 && !a.Live() && a.SessionEpoch == c.epoch && a.State != wire.AttemptLost {
		writeJSON(w, http.StatusOK, struct{}{})
		return
	}
	if !a.Live() {
		msg := fmt.Sprintf("stale result rejected: outcome %s, exit code %d", res.Outcome, res.ExitCode)
		err := s.opt.DB.RecordStaleResult(r.Context(), a.ID, msg, s.now())
		if err != nil && !errors.Is(err, store.ErrStale) {
			s.fail(w, r, "store", err)
			return
		}
		if err == nil {
			s.changed()
		}
	}
	staleErr(w, "lease is not live for this session")
}

func knownOutcome(o wire.Outcome) bool {
	switch o {
	case wire.OutcomePassed, wire.OutcomeFailed, wire.OutcomeTimeout, wire.OutcomeSHAMismatch:
		return true
	}
	return false
}

// finalizeFor resolves the posted result into the attempt's outcome (§3.2):
//
//   - sha_mismatch, or a result naming another attempt or commit:
//     infra_error (source_mismatch);
//   - passed: passed, exit 0;
//   - failed or timeout: failed with the job's exit code (86 included; a
//     zero code is reported as 1, so a failure never reads as success), or
//     canceled when the hub had requested a cancel: the worker killed the
//     job because the hub asked (the §3.2 "canceled" row; the store ends a
//     live leg failed with reason timeout for the timeout backstop).
//
// Workers are unmetered: nothing is billed. Artifacts are complete only when
// the worker says every upload was accepted; anything else is incomplete,
// which makes the attempt uncacheable (§3.1 step 5).
func (s *Server) finalizeFor(d store.AttemptDetail, res wire.Result, now time.Time) store.Finalize {
	a, commit := d.Attempt, d.Run.CommitSHA
	f := store.Finalize{AttemptID: a.ID, ArtifactsState: wire.ArtifactsIncomplete, CacheAllowed: true,
		CacheExpiresAt: s.cacheExpiry(d, now), Now: now}
	if res.Artifacts == wire.ArtifactsComplete { // absent or unknown: never cacheable by omission
		f.ArtifactsState = wire.ArtifactsComplete
	}
	if res.StartedAt > 0 {
		f.StartedAt = clampTime(time.Unix(res.StartedAt, 0), a.CreatedAt, now)
	}
	mismatch := (res.Attempt != "" && res.Attempt != a.ID) ||
		(res.ExpectedSHA != "" && res.ExpectedSHA != commit) ||
		(res.ObservedSHA != "" && res.ObservedSHA != commit)
	switch {
	case res.Outcome == wire.OutcomeSHAMismatch || mismatch:
		f.State, f.ErrClass = wire.AttemptInfraError, wire.ErrClassSourceMismatch
		f.ErrMsg = "the worker built another attempt or commit"
	case res.Outcome == wire.OutcomePassed:
		zero := 0
		f.State, f.ExitCode = wire.AttemptPassed, &zero
	default:
		code := res.ExitCode
		if code == 0 {
			code = 1
		}
		f.State, f.ExitCode = wire.AttemptFailed, &code
		if res.Outcome == wire.OutcomeTimeout {
			f.ErrMsg = detailTimeout
		}
		if !a.CancelRequestedAt.IsZero() {
			f.State = wire.AttemptCanceled
		}
	}
	return f
}

// cacheExpiry is now + min(retention.cache, retention.logs, and
// retention.artifacts when the job declares artifacts) (§4.5). An unset
// retention does not bound it.
func (s *Server) cacheExpiry(d store.AttemptDetail, now time.Time) time.Time {
	ret := s.opt.Retention
	bounds := []time.Duration{ret.Cache.Std(), ret.Logs.Std()}
	if len(d.Leg.JobSpec.Artifacts) > 0 {
		bounds = append(bounds, ret.Artifacts.Std())
	}
	var ttl time.Duration
	for _, b := range bounds {
		if b > 0 && (ttl == 0 || b < ttl) {
			ttl = b
		}
	}
	return now.Add(ttl)
}

func clampTime(t, lo, hi time.Time) time.Time {
	if t.Before(lo) {
		return lo
	}
	if t.After(hi) {
		return hi
	}
	return t
}
