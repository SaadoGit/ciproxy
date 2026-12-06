package hub

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/SaadoGit/ciproxy/internal/config"
	"github.com/SaadoGit/ciproxy/internal/power"
	"github.com/SaadoGit/ciproxy/internal/provider"
	"github.com/SaadoGit/ciproxy/internal/router"
	"github.com/SaadoGit/ciproxy/internal/store"
	"github.com/SaadoGit/ciproxy/internal/wire"
)

const (
	defaultPowerIdleTimeout = 15 * time.Minute
	defaultPowerWakeTimeout = 3 * time.Minute
	defaultPowerMaxUptime   = 2 * time.Hour
	powerSleepBackoff       = 60 * time.Second
)

// powerRuntime is the hub's in-memory view of one power-managed worker (R6-4, R6-8).
// All mutations happen under h.powerMu; no network or CLI IO runs under the
// lock or on the scheduler goroutine (I2, W5). Static power settings and ctrl
// are stored here so power.go never nests h.provMu inside h.powerMu.
type powerRuntime struct {
	ctrl          power.Controller
	driver        string
	mode          string
	idleTimeout   time.Duration
	wakeTimeout   time.Duration
	wakePenalty   int
	maxUptime     time.Duration
	state         power.State
	inFlight      bool
	wakePending   bool
	runningSince  time.Time
	idleSince     time.Time
	wakeStartedAt time.Time
	sleepAt       time.Time
	sleepBootID   string
	sleepBackoff  time.Time
	lastError     string
}

func newPowerRuntime(ctrl power.Controller, pw *config.Power) *powerRuntime {
	rt := &powerRuntime{
		ctrl:        ctrl,
		driver:      ctrl.Driver(),
		mode:        config.PowerModeStop,
		idleTimeout: defaultPowerIdleTimeout,
		wakeTimeout: defaultPowerWakeTimeout,
		state:       power.StateUnknown,
	}
	if pw != nil {
		if pw.Mode != "" {
			rt.mode = pw.Mode
		}
		if pw.IdleTimeout > 0 {
			rt.idleTimeout = pw.IdleTimeout.Std()
		}
		if pw.WakeTimeout > 0 {
			rt.wakeTimeout = pw.WakeTimeout.Std()
		}
		if pw.WakePenalty > 0 {
			rt.wakePenalty = pw.WakePenalty
		}
		if pw.MaxUptime > 0 {
			rt.maxUptime = pw.MaxUptime.Std()
		}
	}
	if rt.mode == config.PowerModeEphemeral && rt.maxUptime == 0 {
		rt.maxUptime = defaultPowerMaxUptime
	}
	return rt
}

func (h *Hub) hasPower(id string) bool {
	h.powerMu.Lock()
	ok := h.power[id] != nil
	h.powerMu.Unlock()
	return ok
}

func (h *Hub) powerIdleTimeout(id string) time.Duration {
	h.powerMu.Lock()
	defer h.powerMu.Unlock()
	if rt := h.power[id]; rt != nil && rt.idleTimeout > 0 {
		return rt.idleTimeout
	}
	return defaultPowerIdleTimeout
}

func (h *Hub) powerWakeTimeout(id string) time.Duration {
	h.powerMu.Lock()
	defer h.powerMu.Unlock()
	if rt := h.power[id]; rt != nil && rt.wakeTimeout > 0 {
		return rt.wakeTimeout
	}
	return defaultPowerWakeTimeout
}

func (h *Hub) powerWakePenalty(id string) int {
	h.powerMu.Lock()
	defer h.powerMu.Unlock()
	if rt := h.power[id]; rt != nil && rt.wakePenalty > 0 {
		return rt.wakePenalty
	}
	return 0
}

func (h *Hub) powerMode(id string) string {
	h.powerMu.Lock()
	defer h.powerMu.Unlock()
	if rt := h.power[id]; rt != nil && rt.mode != "" {
		return rt.mode
	}
	return config.PowerModeStop
}

func (h *Hub) powerMaxUptime(id string) time.Duration {
	h.powerMu.Lock()
	defer h.powerMu.Unlock()
	if rt := h.power[id]; rt != nil {
		return rt.maxUptime
	}
	return 0
}

func (h *Hub) powerPastMaxUptime(id string, now time.Time) bool {
	h.powerMu.Lock()
	defer h.powerMu.Unlock()
	rt := h.power[id]
	if rt == nil || rt.mode != config.PowerModeEphemeral || rt.maxUptime <= 0 || rt.state != power.StateRunning || rt.runningSince.IsZero() {
		return false
	}
	return !now.Before(rt.runningSince.Add(rt.maxUptime))
}

func (h *Hub) powerSnapshot(id string) *wire.PowerStatus {
	h.powerMu.Lock()
	rt := h.power[id]
	if rt == nil {
		h.powerMu.Unlock()
		return nil
	}
	snap := &wire.PowerStatus{
		Driver:        rt.driver,
		Mode:          rt.mode,
		State:         string(rt.state),
		IdleTimeoutS:  int64(rt.idleTimeout / time.Second),
		WakePenalty:   rt.wakePenalty,
		IdleSince:     unixOf(rt.idleSince),
		WakeStartedAt: unixOf(rt.wakeStartedAt),
		LastError:     rt.lastError,
	}
	h.powerMu.Unlock()
	return snap
}

func (h *Hub) powerState(id string) power.State {
	h.powerMu.Lock()
	defer h.powerMu.Unlock()
	if rt := h.power[id]; rt != nil {
		return rt.state
	}
	return power.StateUnknown
}

// startPower checks the initial cloud power state of every power-managed
// worker asynchronously at hub startup.
func (h *Hub) startPower() {
	type item struct {
		id   string
		ctrl power.Controller
	}
	h.provMu.RLock()
	items := make([]item, 0, len(h.powerCtrls))
	for id, ctrl := range h.powerCtrls {
		items = append(items, item{id: id, ctrl: ctrl})
	}
	h.provMu.RUnlock()
	for _, it := range items {
		h.startPowerOne(it.id, it.ctrl)
	}
}

// startPowerOne asynchronously queries ctrl.State for one power-managed worker.
func (h *Hub) startPowerOne(id string, ctrl power.Controller) {
	h.wg.Add(1)
	go func() {
		defer h.wg.Done()
		st, err := ctrl.State(h.ctx)
		if h.ctx.Err() != nil {
			return
		}
		h.powerMu.Lock()
		if rt := h.power[id]; rt != nil && rt.ctrl == ctrl && !rt.inFlight {
			if err != nil {
				rt.lastError = h.scrubText(err.Error())
			} else if rt.state == power.StateUnknown {
				rt.state = st
				if st == power.StateRunning && rt.runningSince.IsZero() {
					rt.runningSince = h.clock.Now()
				}
				rt.lastError = ""
			}
		}
		h.powerMu.Unlock()
		h.notify()
	}()
}

// reconcilePower updates in-memory power state from worker heartbeats and
// enforces wake_timeout. Runs on the scheduler goroutine (no IO except SQLite
// failure recording on timeout).
func (h *Hub) reconcilePower(ctx context.Context, v *view, now time.Time, soon func(time.Time)) {
	var timedOut []string
	h.powerMu.Lock()
	for _, p := range v.ps {
		rt := h.power[p.id]
		if rt == nil {
			continue
		}
		fresh := p.worker != nil && !p.worker.LastSeenAt.IsZero() && now.Sub(p.worker.LastSeenAt) <= router.WorkerFreshness
		switch {
		case fresh && rt.state == power.StateStarting:
			if !p.worker.LastSeenAt.Before(rt.wakeStartedAt) {
				rt.state = power.StateRunning
				rt.runningSince = now
				rt.wakeStartedAt = time.Time{}
				rt.idleSince = time.Time{}
				rt.lastError = ""
			}
		case fresh && rt.state == power.StateStopped:
			// Ignore heartbeats from before Sleep (or the same boot's shutdown grace)
			// so a stopped VM is not immediately flipped back to running before it halts.
			newBoot := rt.sleepBootID != "" && p.worker.BootID != "" && p.worker.BootID != rt.sleepBootID
			pastGrace := rt.sleepAt.IsZero() || p.worker.LastSeenAt.After(rt.sleepAt.Add(router.WorkerFreshness))
			if newBoot || pastGrace {
				rt.state = power.StateRunning
				rt.runningSince = now
				rt.idleSince = time.Time{}
				rt.sleepAt = time.Time{}
				rt.sleepBootID = ""
				rt.lastError = ""
			}
		case fresh && rt.state == power.StateUnknown:
			rt.state = power.StateRunning
			rt.runningSince = now
			rt.idleSince = time.Time{}
			rt.lastError = ""
		case !fresh && rt.state == power.StateRunning:
			if rt.mode == config.PowerModeEphemeral {
				// Give an already-running ephemeral VM discovered at hub startup
				// one WorkerFreshness window to reconnect before terminating it;
				// once past that window (or once a connected worker goes stale),
				// terminate it so it cannot bill forever or wedge Wake().
				graceEnd := rt.runningSince.Add(router.WorkerFreshness)
				if !rt.runningSince.IsZero() && now.Before(graceEnd) {
					soon(graceEnd)
				} else if p.live == 0 && !rt.inFlight {
					if !rt.sleepBackoff.IsZero() && now.Before(rt.sleepBackoff) {
						soon(rt.sleepBackoff)
					} else {
						h.startSleepLocked(p.id, now, workerBootID(p.worker))
					}
				}
			} else {
				rt.state = power.StateStopped
				rt.runningSince = time.Time{}
				rt.idleSince = time.Time{}
			}
		}
		if rt.state == power.StateStarting && !rt.wakeStartedAt.IsZero() {
			deadline := rt.wakeStartedAt.Add(rt.wakeTimeout)
			if !now.Before(deadline) {
				rt.wakeStartedAt = time.Time{}
				rt.lastError = "wake timed out before worker synced"
				if rt.mode == config.PowerModeEphemeral && !rt.inFlight {
					// Tear down the failed ephemeral VM so it never leaks or
					// blocks the next idempotent Wake().
					h.startSleepLocked(p.id, now, "")
				} else {
					rt.state = power.StateUnknown
				}
				timedOut = append(timedOut, p.id)
			} else {
				soon(deadline)
			}
		}
	}
	h.powerMu.Unlock()
	for _, id := range timedOut {
		h.recordFailure(ctx, id, &provider.Error{Class: provider.ClassTransient, Err: errors.New("power wake timed out before worker synced")}, false)
	}
}

// checkIdleSleep sleeps any running power-managed worker that has hit its
// ephemeral max_uptime cap (once drained to live == 0) or has had zero live
// attempts and no queued leg selecting it for idle_timeout.
func (h *Hub) checkIdleSleep(v *view, wanted map[string]bool, now time.Time, soon func(time.Time)) {
	h.powerMu.Lock()
	defer h.powerMu.Unlock()
	for _, p := range v.ps {
		rt := h.power[p.id]
		if rt == nil {
			continue
		}
		if rt.mode == config.PowerModeEphemeral && rt.maxUptime > 0 && !rt.runningSince.IsZero() && rt.state == power.StateRunning && !rt.inFlight {
			capAt := rt.runningSince.Add(rt.maxUptime)
			if !now.Before(capAt) {
				if p.live == 0 {
					if !rt.sleepBackoff.IsZero() && now.Before(rt.sleepBackoff) {
						soon(rt.sleepBackoff)
					} else {
						h.startSleepLocked(p.id, now, workerBootID(p.worker))
					}
					continue
				}
			} else {
				soon(capAt)
			}
		}
		if p.live > 0 || wanted[p.id] || rt.state != power.StateRunning || rt.inFlight || rt.wakePending {
			rt.idleSince = time.Time{}
			continue
		}
		if rt.idleSince.IsZero() {
			rt.idleSince = now
		}
		sleepAt := rt.idleSince.Add(rt.idleTimeout)
		if !rt.sleepBackoff.IsZero() && rt.sleepBackoff.After(sleepAt) {
			sleepAt = rt.sleepBackoff
		}
		if now.Before(sleepAt) {
			soon(sleepAt)
			continue
		}
		h.startSleepLocked(p.id, now, workerBootID(p.worker))
	}
}

func workerBootID(w *store.Worker) string {
	if w == nil {
		return ""
	}
	return w.BootID
}

// requestWake initiates an asynchronous Wake for id if not already waking.
// Returns the wake deadline when starting (zero if no controller).
func (h *Hub) requestWake(id string, now time.Time) time.Time {
	h.powerMu.Lock()
	defer h.powerMu.Unlock()
	rt := h.power[id]
	if rt == nil {
		return time.Time{}
	}
	rt.idleSince = time.Time{}
	if rt.state == power.StateStopping {
		rt.wakePending = true
		return time.Time{}
	}
	if rt.state == power.StateStarting {
		if !rt.wakeStartedAt.IsZero() {
			return rt.wakeStartedAt.Add(rt.wakeTimeout)
		}
		return time.Time{}
	}
	if rt.inFlight {
		return time.Time{}
	}
	h.startWakeLocked(id, now)
	return now.Add(rt.wakeTimeout)
}

func (h *Hub) startWakeLocked(id string, now time.Time) {
	rt := h.power[id]
	if rt == nil || rt.ctrl == nil {
		return
	}
	ctrl := rt.ctrl
	rt.state = power.StateStarting
	rt.inFlight = true
	rt.wakePending = false
	rt.wakeStartedAt = now
	rt.idleSince = time.Time{}
	rt.lastError = ""
	h.wg.Add(1)
	go func() {
		defer h.wg.Done()
		err := ctrl.Wake(h.ctx)
		h.powerMu.Lock()
		active := h.power[id] == rt
		if active {
			rt.inFlight = false
			if err != nil {
				if rt.state == power.StateStarting {
					rt.state = power.StateUnknown
					rt.wakeStartedAt = time.Time{}
				}
				rt.lastError = h.scrubText(err.Error())
			}
		}
		h.powerMu.Unlock()
		if active && err != nil && h.ctx.Err() == nil {
			h.recordFailure(h.ctx, id, &provider.Error{Class: provider.ClassTransient, Err: fmt.Errorf("power wake: %w", err)}, false)
			return
		}
		h.notify()
	}()
}

// requestSleep initiates an asynchronous Sleep for id.
func (h *Hub) requestSleep(id string, now time.Time, bootID string) {
	h.powerMu.Lock()
	defer h.powerMu.Unlock()
	rt := h.power[id]
	if rt == nil || rt.inFlight || rt.state == power.StateStopped || rt.state == power.StateStopping {
		return
	}
	h.startSleepLocked(id, now, bootID)
}

func (h *Hub) startSleepLocked(id string, now time.Time, bootID string) {
	rt := h.power[id]
	if rt == nil || rt.ctrl == nil {
		return
	}
	ctrl := rt.ctrl
	rt.state = power.StateStopping
	rt.inFlight = true
	rt.runningSince = time.Time{}
	rt.idleSince = time.Time{}
	rt.wakeStartedAt = time.Time{}
	rt.sleepAt = now
	rt.sleepBootID = bootID
	rt.lastError = ""
	h.wg.Add(1)
	go func() {
		defer h.wg.Done()
		err := ctrl.Sleep(h.ctx)
		h.powerMu.Lock()
		if h.power[id] == rt {
			rt.inFlight = false
			if err == nil {
				rt.state = power.StateStopped
				rt.runningSince = time.Time{}
				rt.sleepBackoff = time.Time{}
				rt.lastError = ""
			} else {
				rt.state = power.StateUnknown
				rt.sleepAt = time.Time{}
				rt.sleepBootID = ""
				rt.lastError = h.scrubText(err.Error())
				rt.sleepBackoff = h.clock.Now().Add(powerSleepBackoff)
				if h.ctx.Err() == nil {
					h.logf("hub: provider %s: power sleep: %s", id, rt.lastError)
				}
			}
			if rt.wakePending && h.ctx.Err() == nil {
				rt.wakePending = false
				h.startWakeLocked(id, h.clock.Now())
			}
		}
		h.powerMu.Unlock()
		h.notify()
	}()
}

// handlePower is POST /v1/providers/{id}/power (R6-4).
func (h *Hub) handlePower(w http.ResponseWriter, r *http.Request) error {
	if _, err := h.knownProvider(r); err != nil {
		return err
	}
	id := r.PathValue("id")
	ctrl := h.powerController(id)
	if ctrl == nil {
		return errorf(http.StatusBadRequest, wire.CodeInvalid, "provider %s has no power controller", id)
	}
	var in wire.PowerRequest
	if err := decode(r, &in); err != nil {
		return err
	}
	now := h.clock.Now()
	switch strings.ToLower(strings.TrimSpace(in.Action)) {
	case "wake":
		h.requestWake(id, now)
		h.notify()
	case "sleep":
		counts, err := h.db.LiveAttemptCounts(r.Context())
		if err != nil {
			return err
		}
		if counts[id] > 0 {
			return errorf(http.StatusConflict, wire.CodeStale, "provider %s has %d live attempt(s); refuse to sleep", id, counts[id])
		}
		var bootID string
		if wk, err := h.db.GetWorker(r.Context(), id); err == nil {
			bootID = wk.BootID
		}
		h.requestSleep(id, now, bootID)
		h.notify()
	case "status":
		st, err := ctrl.State(r.Context())
		h.powerMu.Lock()
		if rt := h.power[id]; rt != nil && rt.ctrl == ctrl {
			if err != nil {
				rt.lastError = h.scrubText(err.Error())
			} else if !rt.inFlight {
				if st == power.StateRunning && rt.state != power.StateRunning {
					rt.runningSince = h.clock.Now()
				} else if st == power.StateStopped || st == power.StateStopping {
					rt.runningSince = time.Time{}
				}
				rt.state = st
				rt.lastError = ""
			}
		}
		h.powerMu.Unlock()
		h.notify()
	default:
		return errorf(http.StatusBadRequest, wire.CodeInvalid, "action must be wake, sleep or status")
	}
	return h.providerReply(w, r.Context(), id)
}
