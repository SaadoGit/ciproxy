package hub

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/ciproxy/ciproxy/internal/power"
	"github.com/ciproxy/ciproxy/internal/provider"
	"github.com/ciproxy/ciproxy/internal/router"
	"github.com/ciproxy/ciproxy/internal/store"
	"github.com/ciproxy/ciproxy/internal/wire"
)

const (
	defaultPowerIdleTimeout = 15 * time.Minute
	defaultPowerWakeTimeout = 3 * time.Minute
	powerSleepBackoff       = 60 * time.Second
)

// powerRuntime is the hub's in-memory view of one power-managed worker (R6-4).
// All mutations happen under h.powerMu; no network or CLI IO runs under the
// lock or on the scheduler goroutine (I2, W5).
type powerRuntime struct {
	driver        string
	state         power.State
	inFlight      bool
	wakePending   bool
	idleSince     time.Time
	wakeStartedAt time.Time
	sleepAt       time.Time
	sleepBootID   string
	sleepBackoff  time.Time
	lastError     string
}

func (h *Hub) hasPower(id string) bool {
	return h.powerCtrls[id] != nil
}

func (h *Hub) powerIdleTimeout(id string) time.Duration {
	if c := h.pcfg[id]; c != nil && c.Power != nil && c.Power.IdleTimeout > 0 {
		return c.Power.IdleTimeout.Std()
	}
	return defaultPowerIdleTimeout
}

func (h *Hub) powerWakeTimeout(id string) time.Duration {
	if c := h.pcfg[id]; c != nil && c.Power != nil && c.Power.WakeTimeout > 0 {
		return c.Power.WakeTimeout.Std()
	}
	return defaultPowerWakeTimeout
}

func (h *Hub) powerWakePenalty(id string) int {
	if c := h.pcfg[id]; c != nil && c.Power != nil && c.Power.WakePenalty > 0 {
		return c.Power.WakePenalty
	}
	return 0
}

func (h *Hub) powerSnapshot(id string) *wire.PowerStatus {
	if !h.hasPower(id) {
		return nil
	}
	h.powerMu.Lock()
	rt := h.power[id]
	if rt == nil {
		h.powerMu.Unlock()
		return nil
	}
	snap := &wire.PowerStatus{
		Driver:        rt.driver,
		State:         string(rt.state),
		IdleTimeoutS:  int64(h.powerIdleTimeout(id) / time.Second),
		WakePenalty:   h.powerWakePenalty(id),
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
	for id, ctrl := range h.powerCtrls {
		h.wg.Add(1)
		go func(id string, ctrl power.Controller) {
			defer h.wg.Done()
			st, err := ctrl.State(h.ctx)
			if h.ctx.Err() != nil {
				return
			}
			h.powerMu.Lock()
			if rt := h.power[id]; rt != nil && !rt.inFlight {
				if err != nil {
					rt.lastError = h.scrubText(err.Error())
				} else if rt.state == power.StateUnknown {
					rt.state = st
					rt.lastError = ""
				}
			}
			h.powerMu.Unlock()
			h.notify()
		}(id, ctrl)
	}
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
				rt.idleSince = time.Time{}
				rt.sleepAt = time.Time{}
				rt.sleepBootID = ""
				rt.lastError = ""
			}
		case fresh && rt.state == power.StateUnknown:
			rt.state = power.StateRunning
			rt.idleSince = time.Time{}
			rt.lastError = ""
		case !fresh && rt.state == power.StateRunning:
			rt.state = power.StateStopped
			rt.idleSince = time.Time{}
		}
		if rt.state == power.StateStarting && !rt.wakeStartedAt.IsZero() {
			deadline := rt.wakeStartedAt.Add(h.powerWakeTimeout(p.id))
			if !now.Before(deadline) {
				rt.state = power.StateUnknown
				rt.wakeStartedAt = time.Time{}
				rt.lastError = "wake timed out before worker synced"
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

// checkIdleSleep sleeps any running power-managed worker that has had zero live
// attempts and no queued leg selecting it for idle_timeout.
func (h *Hub) checkIdleSleep(v *view, wanted map[string]bool, now time.Time, soon func(time.Time)) {
	h.powerMu.Lock()
	defer h.powerMu.Unlock()
	for _, p := range v.ps {
		rt := h.power[p.id]
		if rt == nil {
			continue
		}
		if p.live > 0 || wanted[p.id] || rt.state != power.StateRunning || rt.inFlight || rt.wakePending {
			rt.idleSince = time.Time{}
			continue
		}
		if rt.idleSince.IsZero() {
			rt.idleSince = now
		}
		sleepAt := rt.idleSince.Add(h.powerIdleTimeout(p.id))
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
			return rt.wakeStartedAt.Add(h.powerWakeTimeout(id))
		}
		return time.Time{}
	}
	if rt.inFlight {
		return time.Time{}
	}
	h.startWakeLocked(id, now)
	return now.Add(h.powerWakeTimeout(id))
}

func (h *Hub) startWakeLocked(id string, now time.Time) {
	rt := h.power[id]
	ctrl := h.powerCtrls[id]
	if rt == nil || ctrl == nil {
		return
	}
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
		rt.inFlight = false
		if err != nil {
			if rt.state == power.StateStarting {
				rt.state = power.StateUnknown
				rt.wakeStartedAt = time.Time{}
			}
			rt.lastError = h.scrubText(err.Error())
		}
		h.powerMu.Unlock()
		if err != nil && h.ctx.Err() == nil {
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
	ctrl := h.powerCtrls[id]
	if rt == nil || ctrl == nil {
		return
	}
	rt.state = power.StateStopping
	rt.inFlight = true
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
		rt.inFlight = false
		if err == nil {
			rt.state = power.StateStopped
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
	ctrl := h.powerCtrls[id]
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
		if rt := h.power[id]; rt != nil {
			if err != nil {
				rt.lastError = h.scrubText(err.Error())
			} else if !rt.inFlight {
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
