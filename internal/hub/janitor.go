package hub

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/SaadoGit/ciproxy/internal/store"
)

// janitor runs at start and hourly (§4.5, §5.6, retention).
func (h *Hub) janitor(ctx context.Context) {
	for {
		h.sweep(ctx)
		if !h.sleep(ctx, time.Hour) {
			return
		}
	}
}

// sweep deletes expired cache entries first, so a hit always has its files
// (§4.5), then expired runs, then log files and artifact directories older
// than their retention. Age is the only rule: a retried leg's first attempt
// keeps its log until it expires, and the files of a deleted run go when
// they age out. An attempt a live cache entry serves keeps its files.
func (h *Hub) sweep(ctx context.Context) {
	now, ret := h.clock.Now(), h.cfg.Retention
	fail := func(what string, err error) bool {
		if err != nil && ctx.Err() == nil {
			h.logf("hub: janitor: %s: %v", what, err)
		}
		return err != nil
	}
	h.sweepRemoteRefs(ctx) // first: a run is deleted only once its owned ref is settled (§2.3)
	if _, err := h.db.DeleteExpiredCache(ctx, now); fail("cache", err) {
		return
	}
	if _, err := h.db.DeleteExpiredRuns(ctx, now.Add(-ret.Runs.Std())); fail("runs", err) {
		return
	}
	expired := func(id string, mod time.Time, retention time.Duration) bool {
		return mod.Before(now.Add(-retention)) && !h.cacheServes(ctx, id, now)
	}
	h.sweepDir(filepath.Join(h.opt.Home, "logs"), func(name string, mod time.Time) {
		if id, ok := strings.CutSuffix(name, ".log"); ok && expired(id, mod, ret.Logs.Std()) {
			fail("log "+id, os.Remove(filepath.Join(h.opt.Home, "logs", name)))
		}
	})
	h.sweepDir(filepath.Join(h.opt.Home, "artifacts"), func(id string, mod time.Time) {
		if expired(id, mod, ret.Artifacts.Std()) {
			fail("artifacts "+id, h.files.RemoveArtifacts(id))
		}
	})
}

// cacheServes reports whether a live cache entry points at the attempt.
func (h *Hub) cacheServes(ctx context.Context, attemptID string, now time.Time) bool {
	d, err := h.db.GetAttempt(ctx, attemptID)
	if errors.Is(err, store.ErrNotFound) {
		return false // a deleted run's attempt: nothing serves it
	}
	if err != nil {
		return true // on a read error, keep
	}
	c, ok, err := h.db.LookupCache(ctx, d.Run.Project, d.Leg.Job, d.Leg.InputHash, now)
	return err != nil || (ok && c.AttemptID == attemptID) // on a read error, keep
}

func (h *Hub) sweepDir(dir string, fn func(name string, mod time.Time)) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if fi, err := e.Info(); err == nil {
			fn(e.Name(), fi.ModTime())
		}
	}
}
