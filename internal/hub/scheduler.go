package hub

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/SaadoGit/ciproxy/internal/config"
	"github.com/SaadoGit/ciproxy/internal/manifest"
	"github.com/SaadoGit/ciproxy/internal/power"
	"github.com/SaadoGit/ciproxy/internal/provider"
	"github.com/SaadoGit/ciproxy/internal/quota"
	"github.com/SaadoGit/ciproxy/internal/router"
	"github.com/SaadoGit/ciproxy/internal/store"
	"github.com/SaadoGit/ciproxy/internal/wire"
)

// The scheduler is one goroutine (I2, W5). It reads SQLite, ranks and claims;
// it never calls a provider, git or the network. It wakes on h.wake, signalled
// after every commit that can change a decision, and on a timer at the
// earliest of: a spill deadline, a queue timeout, a lease expiry and a
// cooldown end (§4.1).

// leaseArm is a lease expiry timer: the column value it was armed with and
// the deadline on the hub's monotonic clock, so a wall-clock step cannot
// expire a lease early (§5.2 Lease). The column re-seeds it after a restart.
type leaseArm struct {
	value, at time.Time
}

func (h *Hub) schedule(ctx context.Context) {
	arms := map[string]leaseArm{}
	for {
		next := h.pass(ctx, arms)
		var timer <-chan time.Time
		if !next.IsZero() {
			timer = h.clock.After(next.Sub(h.clock.Now()))
		}
		select {
		case <-ctx.Done():
			return
		case <-h.wake:
		case <-timer:
		}
	}
}

// pass makes every decision that is due and returns the next deadline (zero:
// none; only events can change anything).
func (h *Hub) pass(ctx context.Context, arms map[string]leaseArm) time.Time {
	now := h.clock.Now()
	var next time.Time
	soon := func(t time.Time) {
		if !t.IsZero() && (next.IsZero() || t.Before(next)) {
			next = t
		}
	}
	failed := func(what string, err error) time.Time {
		if ctx.Err() == nil {
			h.logf("hub: scheduler: %s: %v", what, err)
		}
		return now.Add(time.Second)
	}

	live, err := h.db.LiveAttempts(ctx, "")
	if err != nil {
		return failed("live attempts", err)
	}
	seen := map[string]bool{}
	for _, d := range live {
		h.startAttempt(d, false) // no-op unless its runner stopped on an error
		a := d.Attempt
		if a.LeaseExpiresAt.IsZero() {
			continue
		}
		seen[a.ID] = true
		arm, ok := arms[a.ID]
		if !ok || !arm.value.Equal(a.LeaseExpiresAt) {
			arm = leaseArm{value: a.LeaseExpiresAt, at: now.Add(a.LeaseExpiresAt.Sub(now))}
			arms[a.ID] = arm
		}
		if now.Before(arm.at) {
			soon(arm.at)
			continue
		}
		h.commit("expire lease "+a.ID, h.db.ExpireLease(ctx, a.ID, arm.value, now))
	}
	for id := range arms {
		if !seen[id] {
			delete(arms, id)
		}
	}

	legs, err := h.db.QueuedLegs(ctx)
	if err != nil {
		return failed("queued legs", err)
	}
	v, err := h.loadView(ctx, now)
	if err != nil {
		return failed("provider view", err)
	}
	for _, d := range live {
		// The live snapshot predates lease expiry at the start of this pass.
		if expiry := d.Attempt.LeaseExpiresAt; expiry.IsZero() || now.Before(expiry) {
			v.noteShard(d.Leg, d.Attempt.ProviderID)
		}
	}
	h.reconcilePower(ctx, v, now, soon)
	wanted := map[string]bool{}
	qt := h.cfg.Routing.QueueTimeout.Std()
	for _, ld := range legs {
		l := ld.Leg
		dec := h.rank(ctx, v, ld, now)
		// queue_timeout counts only while no provider passes the filters; a
		// busy or waking eligible provider means keep waiting (§4.2).
		if len(dec.Order) == 0 {
			if expiry := l.RunnableAt.Add(qt); now.Before(expiry) {
				soon(expiry)
			} else {
				h.commit("queue timeout "+l.ID, h.db.ExpireQueuedLeg(ctx, l.ID, l.RunnableAt, now))
			}
			continue
		}
		switch dec.Action {
		case router.Claim:
			wanted[dec.ProviderID] = true
			h.claim(ctx, v, ld, dec, now)
		case router.Wake:
			wanted[dec.ProviderID] = true
			if dl := h.requestWake(dec.ProviderID, now); !dl.IsZero() {
				soon(dl)
			}
		case router.Wait:
			wanted[dec.Order[0]] = true
			soon(dec.WakeAt)
		case router.EnsureSource:
			// A source task publishes the run for dec.ProviderID on its own
			// goroutine (§5.4, remote.go); its commit wakes this loop. A run
			// decided without IO is ranked again at once.
			if run, ok := h.ensureSource(ld.Run, dec.ProviderID); ok {
				ld.Run = run
				if dec = h.rank(ctx, v, ld, now); dec.Action == router.Claim {
					wanted[dec.ProviderID] = true
					h.claim(ctx, v, ld, dec, now)
				}
			}
		}
	}
	h.checkIdleSleep(v, wanted, now, soon)
	for _, p := range v.ps {
		if p.health.CooldownUntil.After(now) {
			soon(p.health.CooldownUntil)
		}
		// A worker that stops syncing leaves the candidates with no event.
		if w := p.worker; w != nil && w.LastSeenAt.Add(router.WorkerFreshness).After(now) {
			soon(w.LastSeenAt.Add(router.WorkerFreshness).Add(time.Second))
		}
	}
	return next
}

// commit logs a transition's unexpected error, and notifies on success. A
// stale guard means another event decided first: nothing to do (§4.1).
func (h *Hub) commit(what string, err error) bool {
	switch {
	case err == nil:
		h.notify()
		return true
	case !errors.Is(err, store.ErrStale) && h.ctx.Err() == nil:
		h.logf("hub: %s: %v", what, err)
	}
	return false
}

// pview is one provider as one scheduler pass sees it.
type pview struct {
	id      string
	info    provider.Info
	cfg     *config.Provider // nil: not in config (unmetered, default concurrency)
	dynamic bool             // registered dynamically via POST /v1/providers (R6-8)
	health  store.ProviderHealth
	status  provider.Status
	worker  *store.Worker // worker-backed providers only; nil until the first sync
	power   *wire.PowerStatus
	live    int
	q       *store.ProviderQuota // metered providers: the current period's row
	period  store.QuotaPeriod
}

type shardSet struct{ run, job string }

// Rebuild from durable live attempts each pass, then include successful claims
// immediately so the next sibling sees the same load even before a worker sync.
func (v *view) noteShard(l store.Leg, provider string) {
	if counts := v.siblings(l); counts != nil {
		counts[provider]++
	}
}

func (v *view) siblings(l store.Leg) map[string]int {
	group := l.JobSpec.ShardGroup
	if group == "" {
		return nil
	}
	if v.shards == nil {
		v.shards = make(map[shardSet]map[string]int)
	}
	k := shardSet{l.RunID, group}
	if v.shards[k] == nil {
		v.shards[k] = make(map[string]int)
	}
	return v.shards[k]
}

type view struct {
	shards map[shardSet]map[string]int
	ps     []*pview
	byID   map[string]*pview
	est    map[[3]string]estBasis // (project, job, provider) → last passed duration
}

type estBasis struct {
	last time.Duration
	ok   bool
}

func (h *Hub) loadView(ctx context.Context, now time.Time) (*view, error) {
	snaps := h.providerSnapshot()
	health, err := h.db.ProviderHealthRows(ctx)
	if err != nil {
		return nil, err
	}
	workers, err := h.db.Workers(ctx)
	if err != nil {
		return nil, err
	}
	counts, err := h.db.LiveAttemptCounts(ctx)
	if err != nil {
		return nil, err
	}
	v := &view{byID: map[string]*pview{}, est: map[[3]string]estBasis{}}
	for _, s := range snaps {
		id := s.id
		p := &pview{id: id, info: s.info, cfg: s.cfg, dynamic: s.dynamic, live: counts[id],
			health: store.ProviderHealth{ProviderID: id, Healthy: true}}
		for _, r := range health {
			if r.ProviderID == id {
				p.health = r
				_ = json.Unmarshal(r.StatusJSON, &p.status) // a bad blob reads as no platforms
			}
		}
		for i := range workers {
			if workers[i].ProviderID == id {
				p.worker = &workers[i]
			}
		}
		if p.cfg != nil && p.cfg.Quota != nil {
			p.period = h.quotaPeriod(p.cfg, now)
			q, err := h.db.QuotaRow(ctx, id, p.period.Start)
			if err != nil {
				return nil, err
			}
			p.q = &q
		}
		p.power = h.powerSnapshot(id)
		v.ps = append(v.ps, p)
		v.byID[id] = p
	}
	return v, nil
}

func (h *Hub) quotaPeriod(c *config.Provider, now time.Time) store.QuotaPeriod {
	start, end := quota.Period(now, c.Quota.ResetDay)
	return store.QuotaPeriod{Start: start, End: end, LimitMin: float64(c.Quota.MonthlyMinutes)}
}

// capacity is workers.slots for a worker-backed provider, else max_concurrent.
func (p *pview) capacity() int {
	if isWorkerInfo(p.info) {
		if p.worker == nil {
			return 0
		}
		return p.worker.Caps.Slots
	}
	if p.cfg != nil && p.cfg.MaxConcurrent > 0 {
		return p.cfg.MaxConcurrent
	}
	return 2 // §2.2 default
}

func isWorkerInfo(i provider.Info) bool { return i.Ref == provider.RefNone }

func (p *pview) weight(pl router.Platform) float64 {
	if p.q == nil {
		return 0 // unmetered
	}
	return weightOf(p.cfg, pl.OS, pl.Arch)
}

// weightOf is the quota weight of a metered provider's platform (§4.4).
func weightOf(c *config.Provider, os, arch string) float64 {
	w := map[string]float64{}
	for k, n := range c.Quota.Weights {
		w[k] = float64(n)
	}
	return quota.Weight(w, os, arch)
}

// estMin is the reservation of a claim on p (§4.4): last passed duration of
// (project, job, provider), else min(timeout, 10m), times the weight.
func (h *Hub) estMin(ctx context.Context, v *view, p *pview, ld store.LegDetail, pl router.Platform) float64 {
	if p.q == nil {
		return 0
	}
	key := [3]string{ld.Run.Project, ld.Leg.Job, p.id}
	b, ok := v.est[key]
	if !ok {
		var err error
		if b.last, b.ok, err = h.db.LastPassedDuration(ctx, ld.Run.Project, ld.Leg.Job, p.id); err != nil {
			b = estBasis{}
		}
		v.est[key] = b
	}
	return quota.Est(b.last, b.ok, jobTimeout(ld.Leg.JobSpec), p.weight(pl))
}

func jobTimeout(j manifest.Job) time.Duration {
	if j.Timeout > 0 {
		return time.Duration(j.Timeout)
	}
	return manifest.BuiltinTimeout
}

// rank builds the router's view of the leg and its candidates and ranks them.
func (h *Hub) rank(ctx context.Context, v *view, ld store.LegDetail, now time.Time) router.Decision {
	j := ld.Leg.JobSpec
	// A container job with fallback: native does not need Docker (R6-7); any
	// other container job does.
	hasContainer := j.Container != nil
	needsDocker := j.Requires.Docker || (hasContainer && j.Container.Fallback != manifest.ContainerFallbackNative)
	leg := router.Leg{
		Siblings: v.siblings(ld.Leg),
		Project:  ld.Run.Project, Job: ld.Leg.Job, Platforms: platforms(j.Requires),
		Docker: needsDocker, HasContainer: hasContainer, Tags: j.Requires.Tags,
		MinTrust: h.requiredTrust(ld.Run.Project, j), RunnableAt: ld.Leg.RunnableAt,
		ExcludedProvider: ld.Leg.ExcludedProvider, PinnedProvider: ld.Run.Flags.Provider,
	}
	var cands []router.Candidate
	for _, p := range v.ps {
		if c, ok := h.candidate(ctx, v, p, ld, now); ok {
			cands = append(cands, c)
		}
	}
	spill := h.cfg.Routing.SpillAfter.Std()
	dec := router.Rank(leg, cands, spill, now)
	// §4.2: the retry may go back to the first provider when it is the only
	// eligible one and the failure was transient.
	if len(dec.Order) == 0 && leg.ExcludedProvider != "" && ld.Leg.ResultAttemptID != "" {
		if prev, err := h.db.GetAttempt(ctx, ld.Leg.ResultAttemptID); err == nil &&
			prev.Attempt.ErrClass == wire.ErrClassTransient {
			leg.ExcludedProvider = ""
			dec = router.Rank(leg, cands, spill, now)
		}
	}
	return dec
}

// platforms is requires os × arch in list order; an empty list matches any.
func platforms(r manifest.Requires) []router.Platform {
	oses, arches := []string(r.OS), []string(r.Arch)
	if len(oses) == 0 {
		oses = []string{""}
	}
	if len(arches) == 0 {
		arches = []string{""}
	}
	var out []router.Platform
	for _, o := range oses {
		for _, a := range arches {
			out = append(out, router.Platform{OS: o, Arch: a})
		}
	}
	if len(out) == 1 && out[0] == (router.Platform{}) {
		return nil
	}
	return out
}

// requiredTrust is max(project, job, each secret's min_trust) (§4.3). A secret
// the hub config does not define cannot be sent anywhere: it requires local.
func (h *Hub) requiredTrust(project string, j manifest.Job) int {
	pt := config.TrustRank(manifest.TrustHostedCI)
	if p, ok := h.cfg.Projects[project]; ok && p.MinTrust != "" {
		pt = config.TrustRank(p.MinTrust)
	}
	jt := config.TrustRank(j.Requires.MinTrust)
	var st []int
	for _, name := range j.Secrets {
		s, ok := h.cfg.Secrets[name]
		if !ok || s.MinTrust == "" {
			st = append(st, config.TrustRank(manifest.TrustLocal))
			continue
		}
		st = append(st, config.TrustRank(s.MinTrust))
	}
	return router.RequiredTrust(pt, max(jt, 1), st)
}

func (h *Hub) candidate(ctx context.Context, v *view, p *pview, ld store.LegDetail, now time.Time) (router.Candidate, bool) {
	c := router.Candidate{
		ID: p.id, Trust: int(p.info.Trust), Priority: p.info.Priority,
		Healthy: p.health.Healthy, Disabled: p.health.Disabled, CooldownUntil: p.health.CooldownUntil,
		Metered: p.q != nil, Source: sourceFor(p.info, ld.Run),
	}
	var offers []router.Platform
	var containerOnly *router.Platform // the worker's Docker daemon platform (R6-9)
	if isWorkerInfo(p.info) {
		wakeable := h.hasPower(p.id)
		c.IsWorker = true
		if p.worker != nil {
			w := p.worker
			c.LastSeen = w.LastSeenAt
			c.Docker, c.DockerOnly, c.Tags = w.Caps.Docker, w.Caps.DockerOnly, w.Caps.Tags
			offers = []router.Platform{{OS: w.Caps.OS, Arch: w.Caps.Arch}}
			if osName, arch, ok := strings.Cut(w.Caps.ContainerPlatform, "/"); ok {
				containerOnly = &router.Platform{OS: osName, Arch: arch}
				offers = append(offers, *containerOnly)
			}
		} else if wakeable && p.cfg != nil && p.cfg.Power != nil && len(p.cfg.Power.Platforms) > 0 {
			c.Docker, c.DockerOnly, c.Tags = p.cfg.Power.Docker, p.cfg.Power.DockerOnly, p.cfg.Power.Tags
			for _, raw := range p.cfg.Power.Platforms {
				if osName, arch, ok := strings.Cut(raw, "/"); ok {
					offers = append(offers, router.Platform{OS: osName, Arch: arch})
				}
			}
		} else {
			return c, false // a worker becomes a candidate at its first sync (§4.3)
		}
		if wakeable {
			c.Wakeable = true
			c.WakePenalty = h.powerWakePenalty(p.id)
			pstate := h.powerState(p.id)
			fresh := p.worker != nil && !p.worker.LastSeenAt.IsZero() && now.Sub(p.worker.LastSeenAt) <= router.WorkerFreshness
			switch {
			case pstate == power.StateStopping || pstate == power.StateStarting || pstate == power.StateStopped || !fresh:
				c.FreeNow = false
				c.NeedsWake = true
			case h.powerPastMaxUptime(p.id, now):
				c.FreeNow = false
			default:
				c.FreeNow = p.worker.Load.Accepting && p.live < p.worker.Caps.Slots
			}
		} else {
			c.FreeNow = p.worker.Load.Accepting && p.live < p.worker.Caps.Slots
		}
	} else {
		c.Docker, c.Tags = p.status.Docker, p.status.Tags
		c.Mapped, c.Jobs = p.status.Jobs != nil, p.status.Jobs
		c.FreeNow = p.live < p.capacity()
		for _, pl := range p.status.Platforms {
			offers = append(offers, router.Platform{OS: pl.OS, Arch: pl.Arch})
		}
	}
	for _, pl := range offers {
		o := router.PlatformOffer{Platform: pl, Weight: p.weight(pl), Admitted: true,
			ContainerOnly: containerOnly != nil && pl == *containerOnly}
		if q := p.q; q != nil && p.cfg.Quota.HardStop {
			o.Admitted = quota.Admit(q.UsedMin, q.ReservedMin, h.estMin(ctx, v, p, ld, pl), p.period.LimitMin)
		}
		c.Platforms = append(c.Platforms, o)
	}
	if q := p.q; q != nil {
		c.OverThreshold = quota.OverThreshold(q.UsedMin, q.ReservedMin, p.period.LimitMin, h.cfg.Routing.SpillThreshold)
	}
	return c, true
}

// sourceFor is the Source filter of §4.3, decided from the provider's
// RefNeed and run.RemoteJSON (remote.go).
func sourceFor(info provider.Info, run store.Run) router.Source {
	return sourceState(info.Ref, run)
}

// claim commits the decision and starts the attempt goroutine after the
// commit (§3.1). Capacity and quota are re-checked inside ClaimLeg.
func (h *Hub) claim(ctx context.Context, v *view, ld store.LegDetail, dec router.Decision, now time.Time) {
	p := v.byID[dec.ProviderID]
	in := store.Claim{
		LegID: ld.Leg.ID, AttemptID: h.newID(), ProviderID: p.id,
		Platform: dec.Platform.OS + "/" + dec.Platform.Arch, Capacity: p.capacity(), Now: now,
	}
	if p.q != nil {
		in.EstMin = h.estMin(ctx, v, p, ld, dec.Platform)
		period := p.period
		in.Quota, in.HardStop = &period, p.cfg.Quota.HardStop
	}
	if isWorkerInfo(p.info) {
		in.LeaseExpiresAt = now.Add(wire.LeaseExpiry) // claim time + 60s (§5.2 Lease)
	}
	a, err := h.db.ClaimLeg(ctx, in)
	if !h.commit("claim "+ld.Leg.ID, err) {
		return
	}
	p.live++
	v.noteShard(ld.Leg, p.id)
	if p.q != nil {
		p.q.ReservedMin += in.EstMin
	}
	h.startAttempt(store.AttemptDetail{Attempt: a, Leg: ld.Leg, Run: ld.Run}, true)
}
