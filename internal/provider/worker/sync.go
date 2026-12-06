package worker

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/SaadoGit/ciproxy/internal/store"
	"github.com/SaadoGit/ciproxy/internal/wire"
)

const maxSyncBody = 1 << 20

// errSession: the worker's session is no longer the current one.
var errSession = errors.New("worker: session is not current")

// handleSync is POST /v1/worker/sync (§5.2).
func (s *Server) handleSync(w http.ResponseWriter, r *http.Request) {
	pid, ok := s.auth(r)
	if !ok {
		unauthorized(w)
		return
	}
	var req wire.SyncRequest
	if !decode(w, r, maxSyncBody, &req) {
		return
	}
	ctx := r.Context()
	receive := s.now() // every lease this sync renews or sends expires at receive + LeaseExpiry

	var epoch int64
	switch {
	case req.Session < 0:
		writeErr(w, http.StatusBadRequest, wire.CodeInvalid, "negative session")
		return
	case req.Session == 0: // hello
		wk, err := s.opt.DB.WorkerHello(ctx, store.Hello{ProviderID: pid, BootID: req.BootID,
			Version: req.Version, Caps: req.Caps, Load: req.Load, Now: receive})
		if errors.Is(err, store.ErrStale) {
			s.staleSession(w, r, pid)
			return
		}
		if err != nil {
			if req.BootID == "" {
				writeErr(w, http.StatusBadRequest, wire.CodeInvalid, "hello without a boot ID")
				return
			}
			s.fail(w, r, "store", err)
			return
		}
		epoch = wk.SessionEpoch
		// A held sync of the previous session answers now (with 409 when
		// the epoch moved).
		s.releaseHeld(pid)
	default:
		err := s.opt.DB.RecordWorkerSync(ctx, store.WorkerSync{ProviderID: pid, Epoch: req.Session,
			Version: req.Version, Caps: req.Caps, Load: req.Load, Now: receive})
		if errors.Is(err, store.ErrStale) {
			s.staleSession(w, r, pid)
			return
		}
		if err != nil {
			s.fail(w, r, "store", err)
			return
		}
		epoch = req.Session
	}

	unknown, err := s.renew(ctx, pid, epoch, req.Leases, receive)
	// The session, the worker's load and capacity, and any renewal or start
	// have committed by now, error or not.
	s.changed()
	if err != nil {
		s.fail(w, r, "store", err)
		return
	}

	// Register before the first computation, so a claim that commits
	// between the computation and the wait still wakes this request.
	var held *waiter
	if req.Session != 0 {
		held = s.hold(pid)
		defer s.unhold(pid, held)
	}
	timer := time.NewTimer(s.opt.Hold)
	defer timer.Stop()
	woken := false
	for last := req.Session == 0; ; {
		reply, err := s.reply(ctx, pid, epoch, receive, unknown)
		if errors.Is(err, errSession) {
			s.staleSession(w, r, pid)
			return
		}
		if err != nil {
			s.fail(w, r, "store", err)
			return
		}
		empty := len(reply.Assign)+len(reply.Cancel)+len(reply.Unknown) == 0
		if last || (woken && !empty) || news(reply, req.Leases) {
			writeJSON(w, http.StatusOK, reply)
			return
		}
		select {
		case <-held.wake:
			woken = true
		case <-held.release:
			last = true
		case <-timer.C:
			last = true
		case <-ctx.Done():
			// The hub is stopping (or the worker left). Never an empty 200: a
			// worker must not count it as a successful sync and move its
			// self-fence deadline (I6).
			writeErr(w, http.StatusServiceUnavailable, wire.CodeUnavailable, "hub stopping")
			return
		}
	}
}

// news reports whether a reply tells the worker something it may not know
// yet. Cancels for leases this request listed are held like an empty reply:
// a worker stopping a job keeps listing it until it is gone, and answering
// each such sync at once would make it loop. They still go out on a wake (a
// claim, or the runner's Cancel call after the cancel commits) and at the
// end of the hold, so a cancel the worker missed waits at most one hold.
func news(reply wire.SyncResponse, listed []wire.LeaseReport) bool {
	if len(reply.Assign)+len(reply.Unknown) > 0 {
		return true
	}
	for _, id := range reply.Cancel {
		if !slices.ContainsFunc(listed, func(l wire.LeaseReport) bool { return l.ID == id }) {
			return true
		}
	}
	return false
}

// staleSession answers 409 with the stored boot ID, so a worker that sent a
// delayed hello from a dead boot can tell (§5.2 Session).
func (s *Server) staleSession(w http.ResponseWriter, r *http.Request, pid string) {
	body := wire.ErrorBody{Code: wire.CodeStale, Message: "session is not current"}
	if wk, err := s.opt.DB.GetWorker(r.Context(), pid); err == nil {
		body.BootID = wk.BootID
	}
	writeJSON(w, http.StatusConflict, body)
}

// renew renews every listed lease under the session and returns the listed
// IDs the hub does not hold live for it (§5.2 Reply "unknown"). A lease
// listed running moves its leg to running.
func (s *Server) renew(ctx context.Context, pid string, epoch int64, leases []wire.LeaseReport, receive time.Time) ([]string, error) {
	var unknown []string
	for _, l := range leases {
		if l.ID == "" {
			continue
		}
		f := store.LeaseFence{AttemptID: l.ID, ProviderID: pid, Epoch: epoch}
		err := s.opt.DB.RenewLease(ctx, f, receive.Add(wire.LeaseExpiry))
		if errors.Is(err, store.ErrStale) {
			if !slices.Contains(unknown, l.ID) {
				unknown = append(unknown, l.ID)
			}
			continue
		}
		if err != nil {
			return nil, err
		}
		if l.State == wire.LeaseRunning {
			// Already running, or the attempt is still dispatching: the
			// next sync that lists it tries again.
			if err := s.opt.DB.MarkStarted(ctx, l.ID, receive, receive); err != nil && !errors.Is(err, store.ErrStale) {
				return nil, err
			}
		}
	}
	return unknown, nil
}

// reply computes the sync reply from SQLite (§5.2 Reply): unacknowledged
// live attempts are sent (and bound to the session), live attempts of the
// session with a cancel requested are cancels, and unknown is what renew
// found.
func (s *Server) reply(ctx context.Context, pid string, epoch int64, receive time.Time, unknown []string) (wire.SyncResponse, error) {
	out := wire.SyncResponse{Session: epoch, LeaseTTLS: int(wire.LeaseTTL / time.Second),
		Assign: []wire.Assignment{}, Cancel: []string{}, Unknown: append([]string{}, unknown...)}
	wk, err := s.opt.DB.GetWorker(ctx, pid)
	if err != nil {
		return out, err
	}
	if wk.SessionEpoch != epoch {
		return out, errSession
	}
	live, err := s.opt.DB.LiveAttempts(ctx, pid)
	if err != nil {
		return out, err
	}
	now := s.now()
	for _, d := range live {
		a := d.Attempt
		switch {
		case !a.CancelRequestedAt.IsZero():
			if a.SessionEpoch == epoch {
				out.Cancel = append(out.Cancel, a.ID)
			}
		case !a.LeaseAcked:
			as, ok, err := s.send(ctx, pid, epoch, d, receive, now)
			if err != nil {
				return out, err
			}
			if ok {
				out.Assign = append(out.Assign, as)
			}
		}
	}
	return out, nil
}

// send turns one unacknowledged attempt into an assignment: it resolves the
// job's secrets (outside any transaction), then SendLease binds the lease to
// the session and moves its expiry. Secrets live only in the returned value.
func (s *Server) send(ctx context.Context, pid string, epoch int64, d store.AttemptDetail, receive, now time.Time) (wire.Assignment, bool, error) {
	a := d.Attempt
	// The guards SendLease re-checks, so a lease that cannot be sent costs
	// no secret resolution.
	if (a.SessionEpoch != 0 && a.SessionEpoch != epoch) || !a.LeaseExpiresAt.After(now) {
		return wire.Assignment{}, false, nil
	}
	secrets, missing := s.resolve(d.Leg.JobSpec.Secrets)
	if missing != "" {
		// A configuration problem, not the worker's: the attempt ends now
		// with the secret's name (never a value), and the retry rule applies.
		err := s.opt.DB.FinalizeAttempt(ctx, store.Finalize{AttemptID: a.ID, State: wire.AttemptInfraError,
			ErrClass: wire.ErrClassInvalid, ErrMsg: fmt.Sprintf("secret %s could not be resolved", missing), Now: now})
		if err != nil && !errors.Is(err, store.ErrStale) {
			return wire.Assignment{}, false, err
		}
		if err == nil {
			s.changed()
		}
		return wire.Assignment{}, false, nil
	}
	f := store.LeaseFence{AttemptID: a.ID, ProviderID: pid, Epoch: epoch}
	err := s.opt.DB.SendLease(ctx, f, receive.Add(wire.LeaseExpiry), now)
	if errors.Is(err, store.ErrStale) {
		return wire.Assignment{}, false, nil
	}
	if err != nil {
		return wire.Assignment{}, false, err
	}
	s.changed()
	return wire.Assignment{
		LeaseID:  a.ID,
		Project:  d.Run.Project,
		Commit:   d.Run.CommitSHA,
		Job:      d.Leg.JobSpec,
		Platform: a.Platform,
		Secrets:  secrets,
		TimeoutS: int64(time.Duration(d.Leg.JobSpec.Timeout) / time.Second),
	}, true, nil
}

// resolve resolves the named secrets; on failure it returns the first name
// that failed. The resolver's error is dropped: it is not needed and could
// describe the secret's source.
func (s *Server) resolve(names []string) (map[string]string, string) {
	out := make(map[string]string, len(names))
	for _, n := range names {
		v, err := s.opt.Secret(n)
		if err != nil || v == "" {
			return nil, n
		}
		out[n] = v
	}
	return out, ""
}
