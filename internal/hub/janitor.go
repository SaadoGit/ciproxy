package hub

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// janitorOrphanGrace keeps the files of an attempt no row references for a
// while, so a file created after the reference snapshot is never removed.
const janitorOrphanGrace = time.Hour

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
// (§4.5), then expired runs, then the files of attempts nothing references
// and files older than their retention.
func (h *Hub) sweep(ctx context.Context) {
	now, ret := h.clock.Now(), h.cfg.Retention
	fail := func(what string, err error) bool {
		if err != nil && ctx.Err() == nil {
			h.logf("hub: janitor: %s: %v", what, err)
		}
		return err != nil
	}
	if _, err := h.db.DeleteExpiredCache(ctx, now); fail("cache", err) {
		return
	}
	if _, err := h.db.DeleteExpiredRuns(ctx, now.Add(-ret.Runs.Std())); fail("runs", err) {
		return
	}
	refs, err := h.db.ReferencedAttempts(ctx)
	if fail("references", err) {
		return
	}
	live, err := h.db.LiveAttempts(ctx, "")
	if fail("live attempts", err) {
		return
	}
	for _, d := range live {
		refs[d.Attempt.ID] = true
	}
	keep := func(id string, mod time.Time, retention time.Duration) bool {
		return mod.After(now.Add(-retention)) && (refs[id] || mod.After(now.Add(-janitorOrphanGrace)))
	}
	h.sweepDir(filepath.Join(h.opt.Home, "logs"), func(name string, mod time.Time) {
		if id, ok := strings.CutSuffix(name, ".log"); ok && !keep(id, mod, ret.Logs.Std()) {
			fail("log "+id, os.Remove(filepath.Join(h.opt.Home, "logs", name)))
		}
	})
	h.sweepDir(filepath.Join(h.opt.Home, "artifacts"), func(id string, mod time.Time) {
		if !keep(id, mod, ret.Artifacts.Std()) {
			fail("artifacts "+id, h.files.RemoveArtifacts(id))
		}
	})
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
