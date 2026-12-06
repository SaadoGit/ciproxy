package hub

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/SaadoGit/ciproxy/internal/config"
	"github.com/SaadoGit/ciproxy/internal/fsstore"
	"github.com/SaadoGit/ciproxy/internal/provider"
	"github.com/SaadoGit/ciproxy/internal/quota"
	"github.com/SaadoGit/ciproxy/internal/store"
	"github.com/SaadoGit/ciproxy/internal/webui"
	"github.com/SaadoGit/ciproxy/internal/wire"
)

// logChunkMax caps the bytes one log response carries.
const logChunkMax = 1 << 20

// Handler is the hub's HTTP API (§5.1). After U1.8 merges, this route table
// belongs to the orchestrator (R2).
func (h *Hub) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok\n") })
	mux.HandleFunc("GET /ui", webui.ServeHTTP)
	mux.HandleFunc("GET /ui/", webui.ServeHTTP)
	c := h.client
	mux.Handle("POST /v1/runs", c(h.handleSubmit))
	mux.Handle("PUT /v1/runs/{id}/bundle", c(h.handleBundle))
	mux.Handle("GET /v1/runs/{id}", c(h.handleRun))
	mux.Handle("POST /v1/runs/{id}/cancel", c(h.handleCancel))
	mux.Handle("GET /v1/runs/{id}/legs/{job}/log", c(h.handleLog))
	mux.Handle("GET /v1/runs/{id}/legs/{job}/artifacts", c(h.handleArtifacts))
	mux.Handle("GET /v1/runs/{id}/legs/{job}/artifacts/{path...}", c(h.handleArtifact))
	mux.Handle("GET /v1/status", c(h.handleStatus))
	mux.Handle("GET /v1/snapshot", c(h.handleSnapshot))
	mux.Handle("POST /v1/providers", c(h.handleCreateProvider))
	mux.Handle("DELETE /v1/providers/{id}", c(h.handleDeleteProvider))
	mux.Handle("POST /v1/providers/{id}/probe", c(h.handleProbe))
	mux.Handle("POST /v1/providers/{id}/usage", c(h.handleUsage))
	mux.Handle("POST /v1/providers/{id}/power", c(h.handlePower))
	mux.Handle("POST /v1/providers/{id}/disabled", c(h.handleSetDisabled))
	mux.HandleFunc("GET /v1/worker-binary/{os}/{arch}", h.handleWorkerBinary)
	if wh := h.opt.WorkerHandler; wh != nil { // does its own worker-token auth
		mux.Handle("POST /v1/worker/sync", wh)
		mux.Handle("/v1/leases/", wh)
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		writeErr(w, http.StatusNotFound, wire.CodeNotFound, "no such route")
	})
	return mux
}

// Serve serves the API on ln until ctx ends, then releases held requests and
// shuts down. With hub.tls set it serves TLS, after checking the key is 0600.
func (h *Hub) Serve(ctx context.Context, ln net.Listener) error {
	srv := &http.Server{Handler: h.Handler(), ReadHeaderTimeout: 10 * time.Second,
		BaseContext: func(net.Listener) context.Context { return h.ctx }}
	t := h.cfg.Hub.TLS
	if t.Key != "" {
		if err := config.CheckPrivateFile(t.Key); err != nil {
			return err
		}
	}
	errc := make(chan error, 1)
	go func() {
		if t.Cert != "" {
			errc <- srv.ServeTLS(ln, t.Cert, t.Key)
		} else {
			errc <- srv.Serve(ln)
		}
	}()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	h.cancel() // held long-polls return at once
	sctx, cancel := context.WithTimeout(context.Background(), shutdownGrace)
	defer cancel()
	err := srv.Shutdown(sctx)
	if errors.Is(err, context.DeadlineExceeded) {
		// Every handler has returned (h.cancel ended the held ones). What is
		// left is a connection that never sent a request: Go counts one as
		// active for 5s after it was accepted. Closing it loses nothing.
		return srv.Close()
	}
	return err
}

// shutdownGrace is how long Serve waits for connections to go idle on stop.
var shutdownGrace = 5 * time.Second

// clientKey carries the authenticated hub.clients name in a request context.
type clientKey struct{}

// clientName is the name of the client whose token authenticated the request.
func clientName(ctx context.Context) string {
	name, _ := ctx.Value(clientKey{}).(string)
	return name
}

// authClient checks the request's Bearer token against hub.clients in constant
// time and returns the matching client name.
func (h *Hub) authClient(r *http.Request) (string, bool) {
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	who := -1
	for i, c := range h.opt.Clients {
		who = subtle.ConstantTimeSelect(subtle.ConstantTimeCompare([]byte(tok), []byte(c.Token)), i, who)
	}
	if !ok || tok == "" || who < 0 {
		return "", false
	}
	return h.opt.Clients[who].Name, true
}

// client wraps a client route: bearer token compared in constant time
// against every client token (§5.1), errors written as wire.ErrorBody. The
// matching client's name rides in the request context (clientName).
func (h *Hub) client(fn func(http.ResponseWriter, *http.Request) error) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name, ok := h.authClient(r)
		if !ok {
			writeErr(w, http.StatusUnauthorized, wire.CodeUnauthorized, "missing or wrong client token")
			return
		}
		r = r.WithContext(context.WithValue(r.Context(), clientKey{}, name))
		err := fn(w, r)
		var ae *apiError
		switch {
		case err == nil:
		case errors.As(err, &ae):
			writeErr(w, ae.status, ae.code, ae.msg)
		case errors.Is(err, store.ErrNotFound), errors.Is(err, os.ErrNotExist):
			writeErr(w, http.StatusNotFound, wire.CodeNotFound, "not found")
		case r.Context().Err() != nil: // the client left or the hub is stopping
			// Never an empty 200: a caller must not read a cut-short answer as success.
			writeErr(w, http.StatusServiceUnavailable, wire.CodeUnavailable, "hub stopping")
		default:
			h.logf("hub: %s %s: %s", r.Method, r.URL.Path, h.scrubText(err.Error()))
			writeErr(w, http.StatusInternalServerError, wire.CodeInternal, "internal error")
		}
	})
}

func writeErr(w http.ResponseWriter, status int, code wire.ErrorCode, msg string) {
	writeJSON(w, status, wire.ErrorBody{Code: code, Message: msg})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func decode(r *http.Request, v any) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	dec.DisallowUnknownFields() // the client sends neither manifest nor hash (I4)
	if err := dec.Decode(v); err != nil {
		return errorf(http.StatusBadRequest, wire.CodeInvalid, "bad request body: %v", err)
	}
	return nil
}

func (h *Hub) handleSubmit(w http.ResponseWriter, r *http.Request) error {
	var in wire.SubmitRequest
	if err := decode(r, &in); err != nil {
		return err
	}
	out, err := h.submit(r.Context(), clientName(r.Context()), in)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

func (h *Hub) handleBundle(w http.ResponseWriter, r *http.Request) error {
	if err := h.upload(r.Context(), r.PathValue("id"), r.Body); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// handleRun is the run view, held while ?wait= equals the version, at most
// wire.MaxHold (§5.1).
func (h *Hub) handleRun(w http.ResponseWriter, r *http.Request) error {
	id, ctx := r.PathValue("id"), r.Context()
	if ws := r.URL.Query().Get("wait"); ws != "" {
		v, err := strconv.ParseInt(ws, 10, 64)
		if err != nil {
			return errorf(http.StatusBadRequest, wire.CodeInvalid, "wait: not a version")
		}
		deadline := h.clock.After(wire.MaxHold)
		for {
			ch := h.changes()
			cur, err := h.db.RunVersion(ctx, id)
			if err != nil {
				return err
			}
			if cur != v || !h.hold(ctx, ch, deadline) {
				break
			}
		}
	}
	d, err := h.db.GetRun(ctx, id)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, runView(d))
	return nil
}

// hold waits for the next commit; false at the deadline or when the request ends.
func (h *Hub) hold(ctx context.Context, ch <-chan struct{}, deadline <-chan time.Time) bool {
	select {
	case <-ch:
		return true
	case <-deadline:
	case <-ctx.Done():
	}
	return false
}

func (h *Hub) handleCancel(w http.ResponseWriter, r *http.Request) error {
	id, ctx := r.PathValue("id"), r.Context()
	if _, err := h.db.GetRun(ctx, id); err != nil {
		return err
	}
	err := h.db.RequestCancel(ctx, id, wire.CancelUser, h.clock.Now())
	if errors.Is(err, store.ErrStale) {
		return errorf(http.StatusConflict, wire.CodeStale, "run %s is not active", id)
	}
	if err != nil {
		return err
	}
	h.notify()
	d, err := h.db.GetRun(ctx, id)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, runView(d))
	return nil
}

// legOf finds the leg of a run by job name.
func legOf(d store.RunDetail, job string) (store.Leg, error) {
	for _, l := range d.Legs {
		if l.Job == job {
			return l, nil
		}
	}
	return store.Leg{}, errorf(http.StatusNotFound, wire.CodeNotFound, "run %s has no job %q", d.Run.ID, job)
}

// handleLog serves public log bytes from offset (§5.5). With follow it
// answers at once when bytes exist, else waits for them at most
// wire.MaxHold, then answers with none.
func (h *Hub) handleLog(w http.ResponseWriter, r *http.Request) error {
	ctx, q := r.Context(), r.URL.Query()
	offset, err := strconv.ParseInt(q.Get("offset"), 10, 64)
	if q.Get("offset") == "" {
		offset, err = 0, nil
	}
	if err != nil || offset < 0 {
		return errorf(http.StatusBadRequest, wire.CodeInvalid, "offset: not a byte offset")
	}
	follow := q.Get("follow") == "1" || q.Get("follow") == "true"
	var deadline <-chan time.Time
	if follow {
		deadline = h.clock.After(wire.MaxHold)
	}
	for {
		ch := h.changes()
		d, err := h.db.GetRun(ctx, r.PathValue("id"))
		if err != nil {
			return err
		}
		leg, err := legOf(d, r.PathValue("job"))
		if err != nil {
			return err
		}
		latest := leg.ResultAttemptID
		var a *store.Attempt
		for i := range d.Attempts {
			if d.Attempts[i].LegID == leg.ID {
				latest = d.Attempts[i].ID // ordered by seq: the last one wins
			}
		}
		id := q.Get("attempt")
		if id == "" {
			id = latest
		}
		for i := range d.Attempts {
			if d.Attempts[i].ID == id && d.Attempts[i].LegID == leg.ID {
				a = &d.Attempts[i]
			}
		}
		if a == nil && id != "" && id == leg.ResultAttemptID { // a cache hit serves another run's attempt
			if ad, err := h.db.GetAttempt(ctx, id); err == nil {
				a = &ad.Attempt
			}
		}
		if a == nil {
			return errorf(http.StatusNotFound, wire.CodeNotFound, "no attempt %q for job %s", id, leg.Job)
		}
		var data []byte
		if offset < a.PublicLogBytes {
			if data, err = h.files.ReadLog(a.ID, offset, min(a.PublicLogBytes-offset, logChunkMax)); err != nil {
				return err
			}
		}
		next := offset + int64(len(data))
		complete := (a.LogComplete || !a.Live()) && next >= a.PublicLogBytes
		if len(data) > 0 || complete || !follow || !h.hold(ctx, ch, deadline) {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			hd := w.Header()
			hd.Set(wire.HeaderAttempt, a.ID)
			hd.Set(wire.HeaderNextOffset, strconv.FormatInt(next, 10))
			hd.Set(wire.HeaderComplete, strconv.FormatBool(complete))
			hd.Set(wire.HeaderLatestAttempt, latest)
			hd.Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = w.Write(data)
			return nil
		}
	}
}

func (h *Hub) resultAttempt(r *http.Request) (string, error) {
	d, err := h.db.GetRun(r.Context(), r.PathValue("id"))
	if err != nil {
		return "", err
	}
	leg, err := legOf(d, r.PathValue("job"))
	if err != nil {
		return "", err
	}
	return leg.ResultAttemptID, nil
}

func (h *Hub) handleArtifacts(w http.ResponseWriter, r *http.Request) error {
	id, err := h.resultAttempt(r)
	if err != nil {
		return err
	}
	out := wire.ArtifactList{Attempt: id, Artifacts: []wire.Artifact{}}
	if id != "" {
		list, err := h.files.ListArtifacts(id) // ciproxy-result.json is not listed
		if err != nil {
			return err
		}
		for _, a := range list {
			out.Artifacts = append(out.Artifacts, wire.Artifact{Path: a.Path, Size: a.Size})
		}
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

func (h *Hub) handleArtifact(w http.ResponseWriter, r *http.Request) error {
	id, err := h.resultAttempt(r)
	if err != nil {
		return err
	}
	rel := r.PathValue("path")
	if id == "" || rel == wire.ResultFile {
		return errorf(http.StatusNotFound, wire.CodeNotFound, "no artifact %q", rel)
	}
	f, err := h.files.OpenArtifact(id, rel)
	if errors.Is(err, fsstore.ErrUnsafePath) {
		return errorf(http.StatusBadRequest, wire.CodeInvalid, "unsafe artifact path")
	}
	if err != nil {
		return err
	}
	defer f.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	if _, err := io.Copy(w, f); err != nil && r.Context().Err() == nil {
		h.logf("hub: artifact %s/%s: %v", id, rel, err) // the body has started: no error body after it (§5.1)
	}
	return nil
}

func (h *Hub) handleStatus(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	runs, err := h.db.ListRuns(ctx, 50)
	if err != nil {
		return err
	}
	queued, err := h.db.QueuedLegs(ctx)
	if err != nil {
		return err
	}
	v, err := h.loadView(ctx, h.clock.Now())
	if err != nil {
		return err
	}
	out := wire.Status{Runs: []wire.Run{}, Queue: []wire.QueuedLeg{}, Providers: []wire.ProviderStatus{}}
	for _, run := range runs {
		out.Runs = append(out.Runs, runView(store.RunDetail{Run: run}))
	}
	for _, l := range queued {
		out.Queue = append(out.Queue, wire.QueuedLeg{RunID: l.Run.ID, Job: l.Leg.Job, RunnableAt: unixOf(l.Leg.RunnableAt)})
	}
	for _, p := range v.ps {
		out.Providers = append(out.Providers, providerView(p))
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

// handleSnapshot streams a transactionally consistent SQLite snapshot of the
// hub database for standby failover replication (R6-5).
func (h *Hub) handleSnapshot(w http.ResponseWriter, r *http.Request) error {
	tmp, err := os.CreateTemp(h.opt.Home, ".snapshot-*.db")
	if err != nil {
		return err
	}
	dst := tmp.Name()
	_ = tmp.Close()
	_ = os.Remove(dst) // VACUUM INTO requires the destination not to exist yet
	defer os.Remove(dst)

	if err := h.db.Snapshot(r.Context(), dst); err != nil {
		return err
	}
	f, err := os.Open(dst)
	if err != nil {
		return err
	}
	defer f.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	if _, err := io.Copy(w, f); err != nil && r.Context().Err() == nil {
		h.logf("hub: snapshot stream: %v", err)
	}
	return nil
}

func (h *Hub) providerReply(w http.ResponseWriter, ctx context.Context, id string) error {
	v, err := h.loadView(ctx, h.clock.Now())
	if err != nil {
		return err
	}
	p := v.byID[id]
	if p == nil {
		return errorf(http.StatusNotFound, wire.CodeNotFound, "no provider %q", id)
	}
	writeJSON(w, http.StatusOK, providerView(p))
	return nil
}

func (h *Hub) knownProvider(r *http.Request) (provider.Provider, error) {
	id := r.PathValue("id")
	p := h.provider(id)
	if p == nil {
		return nil, errorf(http.StatusNotFound, wire.CodeNotFound, "no provider %q", id)
	}
	return p, nil
}

// handleProbe probes now (on the request goroutine, never the scheduler's)
// and answers the provider's status, its last_error included.
func (h *Hub) handleProbe(w http.ResponseWriter, r *http.Request) error {
	p, err := h.knownProvider(r)
	if err != nil {
		return err
	}
	_ = h.probe(r.Context(), p)
	return h.providerReply(w, r.Context(), r.PathValue("id"))
}

// handleUsage is `providers --set-used ID=MIN` (§4.4).
func (h *Hub) handleUsage(w http.ResponseWriter, r *http.Request) error {
	if _, err := h.knownProvider(r); err != nil {
		return err
	}
	var in wire.UsageAdjust
	if err := decode(r, &in); err != nil {
		return err
	}
	id := r.PathValue("id")
	c := h.providerCfg(id)
	if c == nil || c.Quota == nil || in.UsedMin < 0 {
		return errorf(http.StatusBadRequest, wire.CodeInvalid, "provider %s is unmetered, or used_min is negative", id)
	}
	now := h.clock.Now()
	if err := h.db.SetUsedMinutes(r.Context(), id, h.quotaPeriod(c, now), in.UsedMin, now); err != nil {
		return err
	}
	h.notify()
	return h.providerReply(w, r.Context(), id)
}

// handleSetDisabled is POST /v1/providers/{id}/disabled: pauses or resumes
// routing new legs to a provider without removing it or interrupting live runs.
func (h *Hub) handleSetDisabled(w http.ResponseWriter, r *http.Request) error {
	if _, err := h.knownProvider(r); err != nil {
		return err
	}
	var in wire.ProviderDisabledRequest
	if err := decode(r, &in); err != nil {
		return err
	}
	id := r.PathValue("id")
	if err := h.db.SetProviderDisabled(r.Context(), id, in.Disabled); err != nil {
		return err
	}
	h.notify()
	return h.providerReply(w, r.Context(), id)
}

func unixOf(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

func runView(d store.RunDetail) wire.Run {
	r := d.Run
	out := wire.Run{ID: r.ID, Project: r.Project, Target: r.Target, Branch: r.Branch, Commit: r.CommitSHA,
		Title: r.Title, Description: r.Description, Client: r.Client,
		SourceState: r.SourceState, State: r.State, CancelReason: r.CancelReason, SupersededBy: r.SupersededBy,
		Error: r.Error, Flags: r.Flags, Version: r.Version, CreatedAt: unixOf(r.CreatedAt), FinishedAt: unixOf(r.FinishedAt)}
	for _, l := range d.Legs {
		wl := wire.Leg{ID: l.ID, Job: l.Job, State: l.State, Reason: l.Reason, After: l.After, ExitCode: l.ExitCode,
			AttemptID: l.AttemptID, ResultAttemptID: l.ResultAttemptID, RunnableAt: unixOf(l.RunnableAt), FinishedAt: unixOf(l.FinishedAt)}
		for _, a := range d.Attempts {
			if a.LegID == l.ID {
				wl.Attempts = append(wl.Attempts, wire.Attempt{ID: a.ID, Seq: a.Seq, Provider: a.ProviderID, Platform: a.Platform,
					State: a.State, CancelRequestedAt: unixOf(a.CancelRequestedAt), ErrClass: a.ErrClass, ErrMsg: a.ErrMsg,
					ExternalID: a.ExternalID, ExternalURL: a.ExternalURL, ExitCode: a.ExitCode, LogBytes: a.PublicLogBytes,
					LogComplete: a.LogComplete, ArtifactsState: a.ArtifactsState, BilledMin: a.BilledMin,
					BilledEstimated: a.BilledEstimated, CreatedAt: unixOf(a.CreatedAt), StartedAt: unixOf(a.StartedAt),
					FinishedAt: unixOf(a.FinishedAt)})
			}
		}
		out.Legs = append(out.Legs, wl)
	}
	return out
}

func trustName(t provider.Trust) string {
	switch t {
	case provider.TrustHostedCI:
		return "hosted-ci"
	case provider.TrustPrivateVM:
		return "private-vm"
	case provider.TrustLocal:
		return "local"
	}
	return ""
}

func providerView(p *pview) wire.ProviderStatus {
	hl := p.health
	out := wire.ProviderStatus{ID: p.id, Type: p.info.Type, Trust: trustName(p.info.Trust), Priority: p.info.Priority,
		Healthy: hl.Healthy, Disabled: hl.Disabled, CooldownUntil: unixOf(hl.CooldownUntil), CooldownClass: hl.CooldownClass,
		ConsecutiveFailures: hl.ConsecutiveFailures, LastError: hl.LastError, LastProbeAt: unixOf(hl.LastProbeAt),
		LastOKAt: unixOf(hl.LastOKAt), LiveAttempts: p.live, Detail: p.status.Detail, Dynamic: p.dynamic}
	if w := p.worker; w != nil {
		out.Platforms = []string{w.Caps.OS + "/" + w.Caps.Arch}
		if w.Caps.ContainerPlatform != "" {
			out.Platforms = append(out.Platforms, w.Caps.ContainerPlatform)
		}
		out.Worker = &wire.WorkerState{BootID: w.BootID, SessionEpoch: w.SessionEpoch, Version: w.Version,
			Caps: w.Caps, Load: w.Load, LastSeenAt: unixOf(w.LastSeenAt)}
	} else if !isWorkerInfo(p.info) {
		for _, pl := range p.status.Platforms {
			out.Platforms = append(out.Platforms, pl.OS+"/"+pl.Arch)
		}
	} else if p.cfg != nil && p.cfg.Power != nil && len(p.cfg.Power.Platforms) > 0 {
		out.Platforms = append([]string(nil), p.cfg.Power.Platforms...)
	}
	if p.power != nil {
		out.Power = p.power
	}
	if q := p.q; q != nil {
		out.Quota = &wire.QuotaStatus{PeriodStart: unixOf(p.period.Start), PeriodEnd: unixOf(p.period.End),
			LimitMin: p.period.LimitMin, UsedMin: q.UsedMin, ReservedMin: q.ReservedMin,
			OverageMin: quota.Overage(q.UsedMin, q.ReservedMin, p.period.LimitMin), HardStop: p.cfg.Quota.HardStop,
			AdjustedAt: unixOf(q.AdjustedAt)}
	}
	return out
}
