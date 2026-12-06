// Package hub is the control plane (DESIGN §1, §3.1, §4, §5): one scheduler
// goroutine that ranks and claims (I2), one goroutine per live attempt that is
// the only caller of provider adapters (§3.1), source intake that pins and
// reads a commit before any leg exists (I4), the client HTTP API, startup
// recovery and the janitor. Every state change goes through internal/store.
package hub

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/SaadoGit/ciproxy/internal/config"
	"github.com/SaadoGit/ciproxy/internal/fsstore"
	"github.com/SaadoGit/ciproxy/internal/power"
	"github.com/SaadoGit/ciproxy/internal/provider"
	"github.com/SaadoGit/ciproxy/internal/provider/worker"
	"github.com/SaadoGit/ciproxy/internal/quota"
	"github.com/SaadoGit/ciproxy/internal/scrub"
	"github.com/SaadoGit/ciproxy/internal/store"
	"github.com/SaadoGit/ciproxy/internal/wire"
)

// ProbeInterval is how often hosted providers are probed (§4.3).
const ProbeInterval = 5 * time.Minute

// Clock is the hub's time source: the system clock in production, a clock
// advanced by hand in tests (the W6 exception).
type Clock interface {
	Now() time.Time
	// After returns a channel that receives once d has elapsed.
	After(d time.Duration) <-chan time.Time
}

type systemClock struct{}

func (systemClock) Now() time.Time                         { return time.Now() }
func (systemClock) After(d time.Duration) <-chan time.Time { return time.After(d) }

// SystemClock is the real clock.
var SystemClock Clock = systemClock{}

// Options configure a Hub. DB and Files are opened by the caller under Home,
// so a worker handler built before the hub can share them.
type Options struct {
	Config *config.Config
	Home   string // config home: repos/<project>.git, artifacts/<attempt>/, the bundle spool
	DB     *store.DB
	Files  *fsstore.Store // opened at Home
	// Clients are the hub.clients entries, tokens resolved; each is an
	// administrator (§6.1). A run records the Name of the one that submitted it.
	Clients []Client
	// Redact lists further credential values scrubbed from hosted logs and
	// from stored error text, with the client tokens (§6.2, §6.3).
	Redact    []string
	Providers []provider.Provider
	// Power maps worker provider IDs to optional on-demand wake/sleep
	// controllers (R6-4).
	Power map[string]power.Controller
	// PowerFactory constructs a power.Controller for dynamically registered
	// worker providers (R6-8). When nil, power.NewWith is used with the hub's
	// home-aware secret resolver and client hub URLs.
	PowerFactory func(id string, pw config.Power) (power.Controller, error)
	// WorkerServer backs live worker registration/revocation (POST/DELETE
	// /v1/providers) and worker-token auth on GET /v1/worker-binary (R6-8).
	// When set and WorkerHandler is nil, WorkerHandler defaults to
	// WorkerServer.Handler().
	WorkerServer *worker.Server
	// WorkerHandler serves POST /v1/worker/sync and /v1/leases/… and does its
	// own worker-token auth; nil makes those routes 404.
	WorkerHandler http.Handler
	// StatusAPI is the GitHub API origin commit statuses are posted to; ""
	// is api.github.com (tests point it at a fake).
	StatusAPI string
	Clock     Clock                         // nil = SystemClock
	Logf      func(format string, a ...any) // nil = discard; never given a credential
}

// Client is one hub.clients entry with its token resolved.
type Client struct {
	Name  string
	Token string
}

// clientTokens are the resolved client tokens, in Options order.
func (o Options) clientTokens() []string {
	toks := make([]string, 0, len(o.Clients))
	for _, c := range o.Clients {
		toks = append(toks, c.Token)
	}
	return toks
}

// Hub is the control plane. Build it with New, then Start it.
type Hub struct {
	opt   Options
	cfg   *config.Config
	db    *store.DB
	files *fsstore.Store
	clock Clock
	logf  func(string, ...any)
	red   *scrub.Redactor

	// provMu guards the live provider registry (R6-8). Never held across
	// SQLite, network, git, or power CLI IO (W5); never nested with powerMu.
	provMu     sync.RWMutex
	providers  map[string]provider.Provider
	infos      map[string]provider.Info    // cached at registration: the scheduler never calls an adapter (I2)
	order      []string                    // provider IDs in registration order
	pcfg       map[string]*config.Provider // config entry by ID; nil when absent
	powerCtrls map[string]power.Controller
	dynamic    map[string]bool // true for providers registered dynamically via POST /v1/providers

	// adminMu serializes live provider create/delete admin mutations so
	// concurrent API calls cannot race on SQLite, secret files, or registries.
	// Never acquired by the scheduler or attempt runners (W5).
	adminMu sync.Mutex

	ids idGen

	wake      chan struct{} // scheduler (§4.1)
	probeWake chan struct{}
	srcWake   chan struct{}

	mu      sync.Mutex
	changed chan struct{} // closed and replaced on every commit: run-version and log waiters (§5.1)

	powerMu sync.Mutex
	power   map[string]*powerRuntime

	projMu    sync.Mutex
	projLocks map[string]*sync.Mutex

	attMu   sync.Mutex
	running map[string]bool // attempts with a goroutine

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// New checks the options and builds a Hub; nothing runs until Start.
func New(opt Options) (*Hub, error) {
	if opt.Config == nil || opt.DB == nil || opt.Files == nil || opt.Home == "" {
		return nil, errors.New("hub: Config, Home, DB and Files are required")
	}
	if opt.Clock == nil {
		opt.Clock = SystemClock
	}
	if opt.Logf == nil {
		opt.Logf = func(string, ...any) {}
	}
	if opt.WorkerServer != nil && opt.WorkerHandler == nil {
		opt.WorkerHandler = opt.WorkerServer.Handler()
	}
	red, err := scrub.New(append(opt.clientTokens(), opt.Redact...)...)
	if err != nil {
		return nil, fmt.Errorf("hub: redactor: %w", err)
	}
	h := &Hub{
		opt: opt, cfg: opt.Config, db: opt.DB, files: opt.Files, clock: opt.Clock, logf: opt.Logf, red: red,
		providers: map[string]provider.Provider{}, infos: map[string]provider.Info{}, pcfg: map[string]*config.Provider{},
		powerCtrls: map[string]power.Controller{}, dynamic: map[string]bool{}, power: map[string]*powerRuntime{},
		wake: make(chan struct{}, 1), probeWake: make(chan struct{}, 1), srcWake: make(chan struct{}, 1),
		changed: make(chan struct{}), projLocks: map[string]*sync.Mutex{}, running: map[string]bool{},
	}
	for i := range opt.Config.Providers {
		h.pcfg[opt.Config.Providers[i].ID] = &opt.Config.Providers[i]
	}
	for _, p := range opt.Providers {
		info := p.Info()
		id := info.ID
		if h.providers[id] != nil {
			return nil, fmt.Errorf("hub: provider %q given twice", id)
		}
		h.providers[id], h.infos[id] = p, info
		h.order = append(h.order, id)
	}
	for id, ctrl := range opt.Power {
		if ctrl == nil {
			continue
		}
		var pw *config.Power
		if c := h.pcfg[id]; c != nil {
			pw = c.Power
		}
		h.powerCtrls[id] = ctrl
		h.power[id] = newPowerRuntime(ctrl, pw)
	}
	h.ctx, h.cancel = context.WithCancel(context.Background())
	return h, nil
}

type provSnap struct {
	id      string
	info    provider.Info
	cfg     *config.Provider
	dynamic bool
}

func (h *Hub) provider(id string) provider.Provider {
	h.provMu.RLock()
	p := h.providers[id]
	h.provMu.RUnlock()
	return p
}

func (h *Hub) providerInfo(id string) (provider.Info, bool) {
	h.provMu.RLock()
	info, ok := h.infos[id]
	h.provMu.RUnlock()
	return info, ok
}

func (h *Hub) providerCfg(id string) *config.Provider {
	h.provMu.RLock()
	c := h.pcfg[id]
	h.provMu.RUnlock()
	return c
}

func (h *Hub) powerController(id string) power.Controller {
	h.provMu.RLock()
	ctrl := h.powerCtrls[id]
	h.provMu.RUnlock()
	return ctrl
}

func (h *Hub) providerSnapshot() []provSnap {
	h.provMu.RLock()
	out := make([]provSnap, 0, len(h.order))
	for _, id := range h.order {
		out = append(out, provSnap{
			id:      id,
			info:    h.infos[id],
			cfg:     h.pcfg[id],
			dynamic: h.dynamic[id],
		})
	}
	h.provMu.RUnlock()
	return out
}

// Start runs the startup sequence (§4.3, §5.2 Hub restart, §5.3 step 4):
// reload dynamic providers from SQLite, seed provider status from config,
// probe hosted providers (asynchronously), extend live leases, recover pending
// sources, rehydrate one goroutine per live attempt, then start the scheduler,
// the source sweep and the janitor. The caller serves the API after Start
// returns.
func (h *Hub) Start() error {
	ctx := h.ctx
	now := h.clock.Now()
	if runs, err := h.db.ListRuns(ctx, 1); err != nil {
		return err
	} else if len(runs) > 0 {
		h.ids.seed(runs[0].ID)
	}
	if err := h.loadDynamicProviders(ctx); err != nil {
		return err
	}
	for _, ps := range h.providerSnapshot() {
		if ps.cfg != nil && !isWorkerInfo(ps.info) {
			b, _ := json.Marshal(seedStatus(ps.cfg))
			if err := h.db.SeedProviderStatus(ctx, ps.id, b); err != nil {
				return err
			}
		}
	}
	if err := h.db.ExtendLiveLeases(ctx, now.Add(wire.LeaseExpiry)); err != nil {
		return err
	}
	h.recoverSources(ctx)
	live, err := h.db.LiveAttempts(ctx, "")
	if err != nil {
		return err
	}
	for _, d := range live {
		if h.provider(d.Attempt.ProviderID) == nil {
			h.logf("hub: attempt %s: provider %s is not configured; left live", d.Attempt.ID, d.Attempt.ProviderID)
		}
		h.startAttempt(d, false)
	}
	for _, loop := range []func(context.Context){h.probeLoop, h.schedule, h.sourceSweep, h.janitor, h.statusLoop} {
		h.wg.Add(1)
		go func() { defer h.wg.Done(); loop(ctx) }()
	}
	h.startPower()
	return nil
}

// Close stops every goroutine (an attempt in flight is resumed by the next
// Start, never re-run) and waits for them. It does not close DB or Files.
func (h *Hub) Close() error {
	h.cancel()
	h.wg.Wait()
	return nil
}

// Changed tells the hub that a commit made elsewhere (the worker handler) may
// change a scheduling decision, a run version or a log: it wakes the
// scheduler and every long-poll waiter.
func (h *Hub) Changed() { h.notify() }

func (h *Hub) notify() {
	h.mu.Lock()
	close(h.changed)
	h.changed = make(chan struct{})
	h.mu.Unlock()
	signal(h.wake)
}

// changes returns the channel closed by the next notify.
func (h *Hub) changes() <-chan struct{} {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.changed
}

func signal(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}

// sleep waits d on the hub clock; false means the hub is stopping.
func (h *Hub) sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-h.clock.After(d):
		return true
	}
}

// attemptRestartPause is how long a runner that stopped on an error keeps
// its attempt before the scheduler may restart it: no tight retry loop.
const attemptRestartPause = 5 * time.Second

// startAttempt starts the attempt's goroutine unless it already has one; the
// scheduler calls it for every live attempt of a configured provider, so an
// attempt whose runner stopped on an error is resumed (never redispatched).
// fresh: the scheduler just claimed it, so nothing was sent to the vendor yet.
func (h *Hub) startAttempt(d store.AttemptDetail, fresh bool) {
	id := d.Attempt.ID
	if h.provider(d.Attempt.ProviderID) == nil {
		return
	}
	h.attMu.Lock()
	defer h.attMu.Unlock()
	if h.running[id] {
		return
	}
	h.running[id] = true
	h.wg.Add(1)
	go func() {
		defer h.wg.Done()
		h.runAttempt(h.ctx, d, fresh)
		if a, err := h.db.GetAttempt(h.ctx, id); h.ctx.Err() == nil && (err != nil || a.Attempt.Live()) {
			h.sleep(h.ctx, attemptRestartPause) // stopped on an error: hand it back to the scheduler later
		}
		h.attMu.Lock()
		delete(h.running, id)
		h.attMu.Unlock()
		signal(h.wake)
	}()
}

// scrubText redacts credentials from error text before it is stored or
// logged (§6.2).
func (h *Hub) scrubText(s string) string {
	r := h.red.Fresh()
	return string(r.Flush(r.Feed(nil, []byte(s))))
}

func (h *Hub) newID() string { return h.ids.next(h.clock.Now()) }

// seedStatus is a hosted provider's Status built from config (§4.3): the
// platforms named by runner and workflow maps, and the mapped jobs.
func seedStatus(c *config.Provider) provider.Status {
	var st provider.Status
	seen := map[string]bool{}
	add := func(key string) {
		os, arch, ok := strings.Cut(key, "/")
		if ok && !seen[key] {
			seen[key] = true
			st.Platforms = append(st.Platforms, provider.Platform{OS: os, Arch: arch})
		}
	}
	for _, k := range sortedKeys(c.Runners) {
		add(k)
	}
	for _, p := range sortedKeys(c.Projects) {
		for _, k := range sortedKeys(c.Projects[p].Workflows) {
			add(k)
		}
	}
	if len(c.Workflows) > 0 {
		st.Jobs = sortedKeys(c.Workflows)
	}
	return st
}

// probeLoop probes every hosted provider at once at start, then every
// ProbeInterval and when a cooldown ends (§4.3). It runs off the scheduler.
func (h *Hub) probeLoop(ctx context.Context) {
	probeAll := func() time.Time {
		var hosted []provider.Provider
		h.provMu.RLock()
		for _, id := range h.order {
			if p := h.providers[id]; p != nil && !isWorkerInfo(h.infos[id]) {
				hosted = append(hosted, p)
			}
		}
		h.provMu.RUnlock()
		var wg sync.WaitGroup
		for _, p := range hosted {
			wg.Add(1)
			go func(p provider.Provider) { defer wg.Done(); _ = h.probe(ctx, p) }(p)
		}
		wg.Wait()
		return h.clock.Now()
	}
	last := probeAll()
	for {
		now := h.clock.Now()
		next := last.Add(ProbeInterval)
		if rows, err := h.db.ProviderHealthRows(ctx); err == nil {
			for _, r := range rows {
				if r.CooldownUntil.After(now) && r.CooldownUntil.Before(next) {
					next = r.CooldownUntil
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-h.clock.After(next.Sub(now)):
			last = probeAll()
		case <-h.probeWake: // a new cooldown: recompute when the next one ends
		}
	}
}

// probe runs one Probe and records it; also the probe route.
func (h *Hub) probe(ctx context.Context, p provider.Provider) error {
	pctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	st, err := p.Probe(pctx)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	id, now := p.Info().ID, h.clock.Now()
	if err == nil {
		b, _ := json.Marshal(st)
		err = h.db.RecordProbe(ctx, id, b, now)
	} else {
		h.recordFailure(ctx, id, err, true)
	}
	h.notify()
	return err
}

// recordFailure feeds the provider's cooldown (§4.4) with a scrubbed message.
func (h *Hub) recordFailure(ctx context.Context, providerID string, err error, probe bool) {
	class, after := provider.ClassTransient, time.Duration(0)
	var pe *provider.Error
	if errors.As(err, &pe) {
		class, after = pe.Class, pe.RetryAfter
	}
	now := h.clock.Now()
	f := store.ProviderFailure{ProviderID: providerID, Class: wire.ErrClass(class), RetryAfter: after,
		Msg: h.scrubText(err.Error()), Probe: probe, Now: now}
	if class == provider.ClassQuota {
		rd := 1
		if c := h.providerCfg(providerID); c != nil && c.Quota != nil {
			rd = c.Quota.ResetDay
		}
		_, f.QuotaPeriodEnd = quota.Period(now, rd)
	}
	if _, err := h.db.RecordProviderFailure(ctx, f); err != nil && ctx.Err() == nil {
		h.logf("hub: provider %s: record failure: %v", providerID, err)
	}
	signal(h.probeWake)
	h.notify()
}

// idGen makes IDs strictly increasing inside the process: wire.NewID orders
// IDs of one millisecond randomly, and supersede and FIFO depend on ID order.
type idGen struct {
	mu   sync.Mutex
	last string
}

const idAlphabet = "0123456789abcdefghjkmnpqrstvwxyz" // wire's Crockford base32

func (g *idGen) seed(id string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if id > g.last {
		g.last = id
	}
}

func (g *idGen) next(now time.Time) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	id, err := wire.NewID(now, rand.Reader)
	if err != nil || id <= g.last {
		id = bump(g.last)
	}
	g.last = id
	return id
}

// bump returns the next ID after id in string order.
func bump(id string) string {
	if id == "" {
		id = strings.Repeat("0", wire.IDLen)
	}
	b := []byte(id)
	for i := len(b) - 1; i >= 0; i-- {
		if k := strings.IndexByte(idAlphabet, b[i]); k < len(idAlphabet)-1 {
			b[i] = idAlphabet[k+1]
			return string(b)
		}
		b[i] = idAlphabet[0]
	}
	return string(b)
}

func sortedKeys[V any](m map[string]V) []string {
	return slices.Sorted(maps.Keys(m))
}
