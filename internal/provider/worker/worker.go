// Package worker is the hub's half of the worker protocol (DESIGN §5.2, §7.1):
// worker sessions, held syncs, fenced leases, log intake, artifact upload,
// result intake, and the `worker` provider.Provider adapter.
//
// Every reply is recomputed from SQLite, so a lost reply needs no recovery
// code. The only in-memory state is the held-sync table: at most one waiting
// sync per worker provider (one worker process per provider ID, so one per
// session). Everything else (sessions, leases, log cursors) is in the store,
// and the store's compare-and-set guards are the fence of invariant I6: a
// stale call answers 409 and changes nothing.
//
// Lease expiry timers belong to the hub's scheduler. This package only moves
// lease_expires_at, to receive time + wire.LeaseExpiry, for every lease a sync
// lists or receives in its reply.
package worker

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/SaadoGit/ciproxy/internal/config"
	"github.com/SaadoGit/ciproxy/internal/fsstore"
	"github.com/SaadoGit/ciproxy/internal/store"
	"github.com/SaadoGit/ciproxy/internal/wire"
)

// Options configure a Server. DB, Files, Tokens and Secret are required.
type Options struct {
	DB    *store.DB
	Files *fsstore.Store
	// ReposDir holds the hub's bare repositories, <ReposDir>/<project>.git.
	ReposDir string
	// Tokens maps each worker provider's resolved token to its provider ID.
	// The caller resolves the config entries' secret refs.
	Tokens map[string]string
	// Secret resolves a hub-held job secret by name (config secrets). It is
	// called while composing a sync reply, and for the log redactor; a value
	// is never stored.
	Secret func(name string) (string, error)
	// Redact lists the hub-held credential values (provider and client
	// tokens) removed from every log. Each must be at least
	// scrub.MinSecretLen bytes, as config validation already requires.
	Redact []string
	// Retention bounds the cache entry a passed attempt writes (§4.5).
	Retention config.Retention
	// Clock is the hub's clock; nil is time.Now.
	Clock func() time.Time
	// Hold is how long a sync with nothing to send is held; zero or more
	// than wire.SyncHold is wire.SyncHold.
	Hold time.Duration
	// Changed is called after every commit a request makes that can change
	// a scheduling decision or a run view (the hub wakes its scheduler and
	// its long-poll waiters). nil is a no-op.
	Changed func()
	// Log receives one line per 5xx answer: the route and an error class,
	// never text a secret resolver produced. nil discards.
	Log *slog.Logger
}

// Server serves the worker routes and backs every worker adapter.
type Server struct {
	opt Options

	tokenMu sync.RWMutex
	tokens  []tokenEntry

	mu   sync.Mutex
	held map[string]*waiter // provider ID → its one held sync

	// logMu serializes log intake, so two posts for one attempt never
	// interleave their file writes between ApplyChunk and AcceptLog. It
	// guards no state of its own.
	logMu sync.Mutex
}

type tokenEntry struct {
	sum      [sha256.Size]byte
	provider string
}

// waiter is one held sync.
type waiter struct {
	wake    chan struct{} // buffered: a commit that can change the reply
	release chan struct{} // closed: a newer sync of the session replaces this one
}

// NewServer returns a Server over opt.
func NewServer(opt Options) *Server {
	if opt.Clock == nil {
		opt.Clock = time.Now
	}
	// I6 margin: a held sync answers up to Hold after its receive time r1,
	// and the lease it sends expires at r1 + LeaseExpiry. A newer sync
	// received at r2 < r1 + Hold releases it, and the two replies can be
	// computed in either order, so the worker may read the newer one and
	// set its deadline to (send ≤ r2) + LeaseTTL while the lease expires at
	// r1 + LeaseExpiry. That deadline precedes the expiry only while
	// Hold < LeaseExpiry − LeaseTTL (60s − 45s = 15s): the hold is capped at
	// SyncHold (10s), well under MaxHold.
	if opt.Hold <= 0 || opt.Hold > wire.SyncHold {
		opt.Hold = wire.SyncHold
	}
	if opt.Changed == nil {
		opt.Changed = func() {}
	}
	if opt.Log == nil {
		opt.Log = slog.New(slog.DiscardHandler)
	}
	s := &Server{opt: opt, held: map[string]*waiter{}}
	for tok, id := range opt.Tokens {
		if tok != "" {
			s.tokens = append(s.tokens, tokenEntry{sum: sha256.Sum256([]byte(tok)), provider: id})
		}
	}
	return s
}

// Handler serves exactly the worker routes of §5.1 and does its own
// worker-token auth. The hub mounts it beside its client routes.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/worker/sync", s.handleSync)
	mux.HandleFunc("GET /v1/leases/{id}/bundle", s.handleBundle)
	mux.HandleFunc("POST /v1/leases/{id}/logs", s.handleLogs)
	mux.HandleFunc("PUT /v1/leases/{id}/artifacts/{path...}", s.handleArtifact)
	mux.HandleFunc("POST /v1/leases/{id}/result", s.handleResult)
	return mux
}

func (s *Server) now() time.Time { return s.opt.Clock() }

// changed tells the hub that a commit may have changed what it shows or decides.
func (s *Server) changed() { s.opt.Changed() }

// auth returns the provider ID of the request's worker token. Every
// configured token is compared, in constant time, over its SHA-256 so that
// neither the content nor the length of a token leaks through timing.
func (s *Server) auth(r *http.Request) (string, bool) {
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || tok == "" {
		return "", false
	}
	sum := sha256.Sum256([]byte(tok))
	match := ""
	s.tokenMu.RLock()
	for _, t := range s.tokens {
		if subtle.ConstantTimeCompare(sum[:], t.sum[:]) == 1 {
			match = t.provider
		}
	}
	s.tokenMu.RUnlock()
	return match, match != ""
}

// AuthRequest authenticates a worker bearer token from r and returns its
// provider ID (R6-8).
func (s *Server) AuthRequest(r *http.Request) (string, bool) {
	return s.auth(r)
}

// AddWorkerTokenHash registers a dynamic worker's token hash live, replacing
// any prior hash registered for providerID (R6-8).
func (s *Server) AddWorkerTokenHash(providerID string, sum [sha256.Size]byte) {
	s.tokenMu.Lock()
	kept := s.tokens[:0]
	for _, t := range s.tokens {
		if t.provider != providerID {
			kept = append(kept, t)
		}
	}
	s.tokens = append(kept, tokenEntry{sum: sum, provider: providerID})
	s.tokenMu.Unlock()
}

// RemoveWorker revokes all token entries for providerID and releases any held
// sync request (R6-8).
func (s *Server) RemoveWorker(providerID string) {
	s.tokenMu.Lock()
	kept := s.tokens[:0]
	for _, t := range s.tokens {
		if t.provider != providerID {
			kept = append(kept, t)
		}
	}
	clear(s.tokens[len(kept):])
	s.tokens = kept
	s.tokenMu.Unlock()
	s.releaseHeld(providerID)
}

// hold registers the caller as its provider's held sync, releasing the one
// it replaces.
func (s *Server) hold(providerID string) *waiter {
	w := &waiter{wake: make(chan struct{}, 1), release: make(chan struct{})}
	s.mu.Lock()
	defer s.mu.Unlock()
	if old := s.held[providerID]; old != nil {
		close(old.release)
	}
	s.held[providerID] = w
	return w
}

// unhold removes w if it is still the provider's held sync.
func (s *Server) unhold(providerID string, w *waiter) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.held[providerID] == w {
		delete(s.held, providerID)
	}
}

// releaseHeld makes the provider's held sync answer now (a hello started a
// new session).
func (s *Server) releaseHeld(providerID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if old := s.held[providerID]; old != nil {
		close(old.release)
		delete(s.held, providerID)
	}
}

// wake makes the provider's held sync recompute its reply: a claim or a
// cancel request has committed.
func (s *Server) wake(providerID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if w := s.held[providerID]; w != nil {
		select {
		case w.wake <- struct{}{}:
		default:
		}
	}
}

// ---- HTTP helpers ----------------------------------------------------------

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, code wire.ErrorCode, msg string) {
	writeJSON(w, status, wire.ErrorBody{Code: code, Message: msg})
}

func unauthorized(w http.ResponseWriter) {
	writeErr(w, http.StatusUnauthorized, wire.CodeUnauthorized, "missing or unknown worker token")
}

func staleErr(w http.ResponseWriter, msg string) {
	writeErr(w, http.StatusConflict, wire.CodeStale, msg)
}

// fail answers 500 with a fixed message and logs the route and class. err is
// logged when given; callers pass nil where the error could come from a
// secret resolver, whose text never reaches a log.
func (s *Server) fail(w http.ResponseWriter, r *http.Request, class string, err error) {
	if r.Context().Err() != nil {
		// The hub is stopping or the worker left mid-request; the store's
		// guards kept state safe. Not an internal error, and never an empty 200.
		writeErr(w, http.StatusServiceUnavailable, wire.CodeUnavailable, "hub stopping")
		return
	}
	attrs := []any{"route", r.Pattern, "class", class}
	if err != nil {
		attrs = append(attrs, "err", err.Error())
	}
	s.opt.Log.Error("worker: request failed", attrs...)
	writeErr(w, http.StatusInternalServerError, wire.CodeInternal, "internal error")
}

// decode reads one JSON body of at most limit bytes.
func decode(w http.ResponseWriter, r *http.Request, limit int64, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	if err := dec.Decode(v); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeErr(w, http.StatusRequestEntityTooLarge, wire.CodeTooLarge, "body too large")
		} else {
			writeErr(w, http.StatusBadRequest, wire.CodeInvalid, "malformed JSON body")
		}
		return false
	}
	return true
}
