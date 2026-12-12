// Package router ranks providers for one runnable leg (DESIGN §4.3). Rank is a
// pure function: it does no IO, reads no clock and keeps no state, so the
// scheduler goroutine can call it without ever blocking. The hub builds Leg and
// Candidate from config, store rows and provider status; this package imports
// no other internal package, so trust levels are plain ints (higher is more
// trusted) and quota admission arrives already decided.
package router

import (
	"cmp"
	"hash/fnv"
	"slices"
	"strings"
	"time"
)

// WorkerFreshness is how recently a worker must have synced to be a candidate.
const WorkerFreshness = 30 * time.Second

// Platform is an os/arch pair. In a Leg an empty field matches anything.
type Platform struct {
	OS, Arch string
}

// Leg is what Rank needs to know about the job leg to place.
type Leg struct {
	// Siblings is nil for an ordinary job. For a worker shard it counts live
	// parts of the same logical job on each provider, including this pass.
	Siblings     map[string]int
	Project, Job string
	// Platforms is the job's requires os×arch, in list order. Empty means any.
	Platforms []Platform
	Docker    bool
	// HasContainer is true when the job declares a container: block, whatever
	// its fallback. Docker is true only when the job cannot run without a
	// Docker daemon, so a fallback: native container job has HasContainer and
	// not Docker (R6-7).
	HasContainer bool
	Tags         []string
	// MinTrust is RequiredTrust of the project, the job and its secrets.
	MinTrust   int
	RunnableAt time.Time
	// ExcludedProvider is legs.excluded_provider; PinnedProvider is --provider.
	// Empty means none.
	ExcludedProvider string
	PinnedProvider   string
}

// Source is the state of a provider's RefNeed for this run (§5.4).
type Source int

const (
	// Satisfied: the provider can already see the source.
	Satisfied Source = iota
	// Satisfiable: it cannot yet, but a source ensure can fix that.
	Satisfiable
	// Blocked: it cannot see the source and nothing can change that.
	Blocked
)

// PlatformOffer is one platform a provider offers.
type PlatformOffer struct {
	Platform
	Weight   float64 // quota weight; 0 is unmetered
	Admitted bool    // quota admission for this leg's estimate, computed by the hub
	// ContainerOnly: the platform is the worker's Docker daemon, not its host
	// (a Linux engine on a Windows host, R6-9). Only legs with a container:
	// block may take it, and only while the worker has Docker.
	ContainerOnly bool
}

// Candidate is one provider as the router sees it.
type Candidate struct {
	ID        string
	Trust     int
	Priority  int
	Mapped    bool     // a mapped provider runs only the jobs in Jobs
	Jobs      []string // "project/job"
	Platforms []PlatformOffer
	Docker    bool
	// DockerOnly: the worker accepts only jobs that declare a container: block,
	// and only while its Docker daemon is available (R6-7).
	DockerOnly bool
	Tags       []string

	Healthy       bool
	Disabled      bool // administratively disabled from routing new legs
	CooldownUntil time.Time
	IsWorker      bool
	LastSeen      time.Time // workers only
	Wakeable      bool      // worker has a PowerController (R6-4): eligible even while stale
	NeedsWake     bool      // worker is asleep, starting, or stopping and must wake before claim
	WakePenalty   int       // priority penalty applied while NeedsWake is true

	Metered       bool
	OverThreshold bool // metered and (used+reserved)/limit ≥ spill_threshold
	FreeNow       bool // worker: accepting && live < slots; hosted: live < max_concurrent
	Source        Source
}

// Action is what the scheduler must do with the leg.
type Action string

const (
	// Claim: call ClaimLeg on ProviderID with Platform.
	Claim Action = "claim"
	// Wait: do nothing now; the leg is reconsidered on the next event, or at WakeAt.
	Wait Action = "wait"
	// EnsureSource: request a source ensure on ProviderID (§5.4), then wait.
	EnsureSource Action = "ensure_source"
	// Wake: start sleeping worker ProviderID (R6-4) and wait for it to sync.
	Wake Action = "wake"
)

// Decision is the result of Rank.
type Decision struct {
	Action     Action
	ProviderID string   // the pick; empty on Wait with no pick
	Platform   Platform // the pick's platform
	// WakeAt is the spill deadline when Wait is due to spill_after; zero otherwise.
	WakeAt time.Time
	// Order lists the eligible provider IDs, best first (debugging and tests).
	Order []string
}

// RequiredTrust is max(project, job, every secret's min_trust) (§4.3 Trust).
func RequiredTrust(project, job int, secretTrusts []int) int {
	m := max(project, job)
	for _, t := range secretTrusts {
		m = max(m, t)
	}
	return m
}

type ranked struct {
	cand     *Candidate
	platform Platform
	weight   float64
	hrw      uint64
}

// Rank filters and orders the candidates for the leg and decides what to do.
// spillAfter is how long a metered provider other than the home may be held
// back from a leg that has been runnable.
func Rank(leg Leg, cands []Candidate, spillAfter time.Duration, now time.Time) Decision {
	var rs []ranked
	for i := range cands {
		c := &cands[i]
		if p, w, ok := eligible(leg, c, now); ok {
			rs = append(rs, ranked{c, p, w, hrw(leg, c.ID)})
		}
	}
	slices.SortFunc(rs, func(a, b ranked) int {
		if leg.Siblings != nil {
			// Do not wake a machine just for a wider spread. Among available
			// workers, balance parts before breaking ties by normal priority.
			if d := cmp.Or(
				cmp.Compare(boolInt(a.cand.Metered), boolInt(b.cand.Metered)),
				cmp.Compare(boolInt(!a.cand.FreeNow), boolInt(!b.cand.FreeNow)),
				cmp.Compare(leg.Siblings[a.cand.ID], leg.Siblings[b.cand.ID])); d != 0 {
				return d
			}
		}
		return cmp.Or(
			cmp.Compare(boolInt(a.cand.OverThreshold), boolInt(b.cand.OverThreshold)),
			cmp.Compare(effectivePriority(b.cand), effectivePriority(a.cand)),
			cmp.Compare(a.weight, b.weight),
			cmp.Compare(b.hrw, a.hrw),
			strings.Compare(a.cand.ID, b.cand.ID), // total order whatever the input order
		)
	})

	d := Decision{Action: Wait, Order: make([]string, len(rs))}
	for i, r := range rs {
		d.Order[i] = r.cand.ID
	}
	for i, r := range rs {
		if r.cand.FreeNow {
			d.ProviderID, d.Platform = r.cand.ID, r.platform
			if i > 0 && r.cand.Metered && now.Sub(leg.RunnableAt) < spillAfter {
				d.WakeAt = leg.RunnableAt.Add(spillAfter)
				return d
			}
			d.Action = Claim
			if r.cand.Source == Satisfiable {
				d.Action = EnsureSource
			}
			return d
		}
		if r.cand.NeedsWake {
			d.ProviderID, d.Platform = r.cand.ID, r.platform
			d.Action = Wake
			return d
		}
	}
	return d
}

func effectivePriority(c *Candidate) int {
	if c.NeedsWake {
		return c.Priority - c.WakePenalty
	}
	return c.Priority
}

// eligible applies the §4.3 filters and returns the platform the provider would
// run the leg on and that platform's weight.
func eligible(leg Leg, c *Candidate, now time.Time) (Platform, float64, bool) {
	if c.Disabled || (leg.Siblings != nil && !c.IsWorker) {
		return Platform{}, 0, false
	}
	if c.ID == leg.ExcludedProvider || (leg.PinnedProvider != "" && c.ID != leg.PinnedProvider) {
		return Platform{}, 0, false
	}
	if c.Trust < leg.MinTrust || c.Source == Blocked {
		return Platform{}, 0, false
	}
	if !c.Healthy || now.Before(c.CooldownUntil) || (c.IsWorker && !c.Wakeable && now.Sub(c.LastSeen) > WorkerFreshness) {
		return Platform{}, 0, false
	}
	if (leg.Docker && !c.Docker) || !subset(leg.Tags, c.Tags) {
		return Platform{}, 0, false
	}
	if c.DockerOnly && (!leg.HasContainer || !c.Docker) {
		return Platform{}, 0, false
	}
	if c.Mapped && !slices.Contains(c.Jobs, leg.Project+"/"+leg.Job) {
		return Platform{}, 0, false
	}
	return choosePlatform(leg.Platforms, c.Platforms, leg.HasContainer && c.Docker)
}

// choosePlatform takes the admitted offers the job accepts, cheapest weight
// first, then the job's list order. A ContainerOnly offer counts only when
// inContainer: the leg has a container and the provider has Docker.
func choosePlatform(required []Platform, offers []PlatformOffer, inContainer bool) (Platform, float64, bool) {
	if len(required) == 0 {
		required = []Platform{{}}
	}
	var best PlatformOffer
	found := false
	for _, req := range required {
		for _, o := range offers {
			if !o.Admitted || (o.ContainerOnly && !inContainer) || !matches(req, o.Platform) {
				continue
			}
			if !found || o.Weight < best.Weight {
				best, found = o, true
			}
		}
	}
	return best.Platform, best.Weight, found
}

func matches(req, offer Platform) bool {
	return (req.OS == "" || req.OS == offer.OS) && (req.Arch == "" || req.Arch == offer.Arch)
}

func subset(want, have []string) bool {
	for _, t := range want {
		if !slices.Contains(have, t) {
			return false
		}
	}
	return true
}

// hrw is the stable home order inside a priority tier: fnv64a(project \0 job \0 provider).
func hrw(leg Leg, providerID string) uint64 {
	h := fnv.New64a()
	h.Write([]byte(leg.Project))
	h.Write([]byte{0})
	h.Write([]byte(leg.Job))
	h.Write([]byte{0})
	h.Write([]byte(providerID))
	return h.Sum64()
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
