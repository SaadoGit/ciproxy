package router

import (
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"
	"time"
)

// Trust levels: hosted-ci < private-vm < local.
const (
	hostedCI  = 1
	privateVM = 2
	local     = 3
)

var now = time.Date(2026, 3, 15, 12, 0, 0, 0, time.UTC)

var (
	linuxArm = Platform{"linux", "arm64"}
	linuxAmd = Platform{"linux", "amd64"}
)

func testLeg() Leg {
	return Leg{
		Project:    "example-app",
		Job:        "fast",
		Platforms:  []Platform{linuxArm},
		MinTrust:   hostedCI,
		RunnableAt: now.Add(-time.Hour),
	}
}

// worker is a healthy, free, unmetered worker that can run testLeg.
func worker(id string) Candidate {
	return Candidate{
		ID: id, Trust: local, IsWorker: true, Healthy: true, LastSeen: now,
		Platforms: []PlatformOffer{{Platform: linuxArm, Admitted: true}},
		FreeNow:   true,
	}
}

// hosted is a healthy, free, metered hosted provider that can run testLeg.
func hosted(id string, weight float64) Candidate {
	return Candidate{
		ID: id, Trust: hostedCI, Healthy: true, Metered: true,
		Platforms: []PlatformOffer{{Platform: linuxArm, Weight: weight, Admitted: true}},
		FreeNow:   true,
	}
}

func TestRank_FiltersCapabilityTrustHealthQuota(t *testing.T) {
	tests := []struct {
		name   string
		leg    func(*Leg)
		cand   func(*Candidate)
		wantIn bool
	}{
		{"baseline is eligible", func(*Leg) {}, func(*Candidate) {}, true},

		{"os mismatch", func(*Leg) {}, func(c *Candidate) { c.Platforms[0].OS = "macos" }, false},
		{"arch mismatch", func(*Leg) {}, func(c *Candidate) { c.Platforms[0].Arch = "amd64" }, false},
		{"leg without arch accepts any arch", func(l *Leg) { l.Platforms = []Platform{{OS: "linux"}} }, func(c *Candidate) { c.Platforms[0].Arch = "amd64" }, true},
		{"leg without platforms accepts any", func(l *Leg) { l.Platforms = nil }, func(c *Candidate) { c.Platforms[0].OS = "windows" }, true},
		{"docker required, absent", func(l *Leg) { l.Docker = true }, func(*Candidate) {}, false},
		{"docker required, present", func(l *Leg) { l.Docker = true }, func(c *Candidate) { c.Docker = true }, true},
		{"tag missing", func(l *Leg) { l.Tags = []string{"xcode"} }, func(c *Candidate) { c.Tags = []string{"android-sdk"} }, false},
		{"tags are a subset", func(l *Leg) { l.Tags = []string{"xcode"} }, func(c *Candidate) { c.Tags = []string{"android-sdk", "xcode"} }, true},
		{"mapped provider without the job", func(*Leg) {}, func(c *Candidate) { c.Mapped, c.Jobs = true, []string{"example-app/ios"} }, false},
		{"mapped provider with another project's job of the same name", func(*Leg) {}, func(c *Candidate) { c.Mapped, c.Jobs = true, []string{"other-app/fast"} }, false},
		{"mapped provider with the job", func(*Leg) {}, func(c *Candidate) { c.Mapped, c.Jobs = true, []string{"example-app/fast"} }, true},
		{"unmapped provider ignores Jobs", func(*Leg) {}, func(c *Candidate) { c.Jobs = []string{"other-app/ios"} }, true},

		{"trust below the minimum", func(l *Leg) { l.MinTrust = local }, func(c *Candidate) { c.Trust = privateVM }, false},
		{"trust equal to the minimum", func(l *Leg) { l.MinTrust = privateVM }, func(c *Candidate) { c.Trust = privateVM }, true},

		{"unhealthy", func(*Leg) {}, func(c *Candidate) { c.Healthy = false }, false},
		{"in cooldown", func(*Leg) {}, func(c *Candidate) { c.CooldownUntil = now.Add(time.Second) }, false},
		{"cooldown ends exactly now", func(*Leg) {}, func(c *Candidate) { c.CooldownUntil = now }, true},
		{"worker last seen 31s ago", func(*Leg) {}, func(c *Candidate) { c.LastSeen = now.Add(-31 * time.Second) }, false},
		{"worker last seen 30s ago", func(*Leg) {}, func(c *Candidate) { c.LastSeen = now.Add(-30 * time.Second) }, true},
		{"hosted provider ignores last_seen", func(*Leg) {}, func(c *Candidate) { c.IsWorker, c.LastSeen = false, time.Time{} }, true},

		{"no admitted platform", func(*Leg) {}, func(c *Candidate) { c.Platforms[0].Admitted = false }, false},

		{"source blocked", func(*Leg) {}, func(c *Candidate) { c.Source = Blocked }, false},
		{"source satisfiable", func(*Leg) {}, func(c *Candidate) { c.Source = Satisfiable }, true},

		{"excluded provider", func(l *Leg) { l.ExcludedProvider = "w" }, func(*Candidate) {}, false},
		{"another provider excluded", func(l *Leg) { l.ExcludedProvider = "x" }, func(*Candidate) {}, true},
		{"pinned to another provider", func(l *Leg) { l.PinnedProvider = "x" }, func(*Candidate) {}, false},
		{"pinned to this provider", func(l *Leg) { l.PinnedProvider = "w" }, func(*Candidate) {}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			leg := testLeg()
			tc.leg(&leg)
			c := worker("w")
			tc.cand(&c)
			d := Rank(leg, []Candidate{c}, 0, now)
			if got := len(d.Order) == 1; got != tc.wantIn {
				t.Fatalf("eligible = %v, want %v (order %v)", got, tc.wantIn, d.Order)
			}
			wantAction := Wait
			if tc.wantIn {
				wantAction = Claim
				if c.Source == Satisfiable {
					wantAction = EnsureSource
				}
			}
			if d.Action != wantAction {
				t.Fatalf("action = %s, want %s", d.Action, wantAction)
			}
		})
	}
}

func TestRank_PlatformChosenInsideQuota(t *testing.T) {
	both := []Platform{linuxArm, linuxAmd}
	tests := []struct {
		name   string
		req    []Platform
		offers []PlatformOffer
		want   Platform
		wantOK bool
	}{
		{"cheapest admitted weight wins over list order", both,
			[]PlatformOffer{{Platform: linuxArm, Weight: 2, Admitted: true}, {Platform: linuxAmd, Weight: 1, Admitted: true}}, linuxAmd, true},
		{"unmetered (0) beats any weight", both,
			[]PlatformOffer{{Platform: linuxArm, Weight: 1, Admitted: true}, {Platform: linuxAmd, Weight: 0, Admitted: true}}, linuxAmd, true},
		{"an unadmitted cheaper platform is skipped", both,
			[]PlatformOffer{{Platform: linuxArm, Weight: 2, Admitted: true}, {Platform: linuxAmd, Weight: 1, Admitted: false}}, linuxArm, true},
		{"equal weights fall back to list order", both,
			[]PlatformOffer{{Platform: linuxAmd, Weight: 1, Admitted: true}, {Platform: linuxArm, Weight: 1, Admitted: true}}, linuxArm, true},
		{"list order is the job's, not the provider's", []Platform{linuxAmd, linuxArm},
			[]PlatformOffer{{Platform: linuxArm, Weight: 1, Admitted: true}, {Platform: linuxAmd, Weight: 1, Admitted: true}}, linuxAmd, true},
		{"platform the job does not require is ignored", []Platform{linuxArm},
			[]PlatformOffer{{Platform: linuxAmd, Weight: 0, Admitted: true}, {Platform: linuxArm, Weight: 5, Admitted: true}}, linuxArm, true},
		{"nothing admitted", both,
			[]PlatformOffer{{Platform: linuxArm, Weight: 1, Admitted: false}, {Platform: linuxAmd, Weight: 1, Admitted: false}}, Platform{}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			leg := testLeg()
			leg.Platforms = tc.req
			c := worker("w")
			c.Platforms = tc.offers
			d := Rank(leg, []Candidate{c}, 0, now)
			if !tc.wantOK {
				if d.Action != Wait || len(d.Order) != 0 {
					t.Fatalf("decision = %+v, want no candidate", d)
				}
				return
			}
			if d.Action != Claim || d.Platform != tc.want {
				t.Fatalf("decision = %+v, want claim on %v", d, tc.want)
			}
		})
	}
}

func TestRank_WeightBreaksPriorityTies(t *testing.T) {
	// Eight ids so that the hrw order cannot accidentally agree with weight.
	for _, heavyFirst := range []bool{false, true} {
		var cands []Candidate
		for i := range 8 {
			c := hosted(fmt.Sprintf("p%d", i), float64(8-i)) // p7 is cheapest
			cands = append(cands, c)
		}
		if heavyFirst {
			slices.Reverse(cands)
		}
		d := Rank(testLeg(), cands, 0, now)
		want := []string{"p7", "p6", "p5", "p4", "p3", "p2", "p1", "p0"}
		if !slices.Equal(d.Order, want) {
			t.Fatalf("order = %v, want %v", d.Order, want)
		}
	}

	// Priority outranks weight.
	cheap, dear := hosted("cheap", 1), hosted("dear", 10)
	dear.Priority = 5
	d := Rank(testLeg(), []Candidate{cheap, dear}, 0, now)
	if !slices.Equal(d.Order, []string{"dear", "cheap"}) {
		t.Fatalf("order = %v, want priority first", d.Order)
	}
}

func TestRank_StickyHomeIsStable(t *testing.T) {
	ids := []string{"mac-1", "mac-2", "linux-1", "linux-2", "hosted-a"}
	base := make([]Candidate, len(ids))
	for i, id := range ids {
		base[i] = worker(id)
	}
	leg := testLeg()
	want := Rank(leg, base, time.Minute, now)
	if want.Action != Claim {
		t.Fatalf("decision = %+v", want)
	}
	// Every permutation of the input lands on the same home.
	permute(base, func(p []Candidate) {
		if got := Rank(leg, p, time.Minute, now); got.ProviderID != want.ProviderID || !slices.Equal(got.Order, want.Order) {
			t.Fatalf("home moved: %+v vs %+v", got, want)
		}
	})
	// Time and an unrelated leg field do not move the home.
	later := leg
	later.RunnableAt = now
	if got := Rank(later, base, time.Minute, now.Add(20*time.Second)); got.ProviderID != want.ProviderID {
		t.Fatalf("home moved with time: %s vs %s", got.ProviderID, want.ProviderID)
	}
	// Homes spread across jobs, so the stickiness is per (project, job), not a global winner.
	homes := map[string]bool{}
	for i := range 20 {
		l := leg
		l.Job = fmt.Sprintf("job-%d", i)
		homes[Rank(l, base, time.Minute, now).ProviderID] = true
	}
	if len(homes) < 2 {
		t.Fatalf("20 jobs all share one home: %v", homes)
	}
}

func permute(cs []Candidate, visit func([]Candidate)) {
	p := slices.Clone(cs)
	var rec func(int)
	rec = func(k int) {
		if k == len(p) {
			visit(p)
			return
		}
		for i := k; i < len(p); i++ {
			p[k], p[i] = p[i], p[k]
			rec(k + 1)
			p[k], p[i] = p[i], p[k]
		}
	}
	rec(0)
}

func TestRank_SpillsWhenHomeBusy_ReturnsWhenFree(t *testing.T) {
	home, other := worker("w1"), worker("w2")
	leg := testLeg()
	// Find which of the two is the home for this leg.
	order := Rank(leg, []Candidate{home, other}, 0, now).Order
	homeID, otherID := order[0], order[1]
	byID := map[string]Candidate{"w1": home, "w2": other}

	set := func(homeFree bool) []Candidate {
		h, o := byID[homeID], byID[otherID]
		h.FreeNow = homeFree
		return []Candidate{h, o}
	}

	if d := Rank(leg, set(true), time.Hour, now); d.Action != Claim || d.ProviderID != homeID {
		t.Fatalf("free home: %+v", d)
	}
	// Busy home: an unmetered worker takes the leg at once, however long spill_after is.
	if d := Rank(leg, set(false), time.Hour, now); d.Action != Claim || d.ProviderID != otherID {
		t.Fatalf("busy home: %+v", d)
	}
	// The order, and so the home, is unchanged by the spill, and the home returns when free.
	if d := Rank(leg, set(false), time.Hour, now); d.Order[0] != homeID {
		t.Fatalf("spill moved the home: %v", d.Order)
	}
	if d := Rank(leg, set(true), time.Hour, now); d.Action != Claim || d.ProviderID != homeID {
		t.Fatalf("home did not return: %+v", d)
	}
	// Nothing free: wait without a wake-up.
	busy := set(false)
	busy[1].FreeNow = false
	if d := Rank(leg, busy, time.Hour, now); d.Action != Wait || d.ProviderID != "" || !d.WakeAt.IsZero() {
		t.Fatalf("all busy: %+v", d)
	}
}

func TestRank_MeteredSpillWaitsSpillAfter(t *testing.T) {
	const spillAfter = 5 * time.Minute
	runnable := now.Add(-time.Minute)
	deadline := runnable.Add(spillAfter)

	busyHome := worker("home")
	busyHome.Priority = 10
	busyHome.FreeNow = false
	busyHome.LastSeen = deadline // keeps the worker fresh at every instant probed below
	gh := hosted("gh", 1)

	leg := testLeg()
	leg.RunnableAt = runnable

	d := Rank(leg, []Candidate{busyHome, gh}, spillAfter, now)
	if d.Action != Wait || d.ProviderID != "gh" || !d.WakeAt.Equal(deadline) {
		t.Fatalf("before the deadline: %+v, want wait until %v", d, deadline)
	}
	if d := Rank(leg, []Candidate{busyHome, gh}, spillAfter, deadline.Add(-time.Nanosecond)); d.Action != Wait {
		t.Fatalf("just before the deadline: %+v", d)
	}
	if d := Rank(leg, []Candidate{busyHome, gh}, spillAfter, deadline); d.Action != Claim || d.ProviderID != "gh" || !d.WakeAt.IsZero() {
		t.Fatalf("at the deadline: %+v", d)
	}

	// A metered provider that is itself the home never waits.
	home := hosted("gh", 1)
	home.Priority = 10
	if d := Rank(leg, []Candidate{home, worker("w")}, spillAfter, now); d.Action != Claim || d.ProviderID != "gh" {
		t.Fatalf("metered home: %+v", d)
	}
	// Spilling onto an unmetered worker never waits.
	metHome := hosted("gh", 1)
	metHome.Priority, metHome.FreeNow = 10, false
	if d := Rank(leg, []Candidate{metHome, worker("w")}, spillAfter, now); d.Action != Claim || d.ProviderID != "w" {
		t.Fatalf("spill onto worker: %+v", d)
	}
	// A satisfiable source on a spill pick still waits first; afterwards it asks for the ensure.
	gh.Source = Satisfiable
	if d := Rank(leg, []Candidate{busyHome, gh}, spillAfter, now); d.Action != Wait {
		t.Fatalf("spill with satisfiable source before deadline: %+v", d)
	}
	if d := Rank(leg, []Candidate{busyHome, gh}, spillAfter, deadline); d.Action != EnsureSource || d.ProviderID != "gh" {
		t.Fatalf("spill with satisfiable source at deadline: %+v", d)
	}
}

func TestRank_SpillClockRestartsOnRequeue(t *testing.T) {
	const spillAfter = 5 * time.Minute
	busyHome := worker("home")
	busyHome.Priority, busyHome.FreeNow = 10, false
	gh := hosted("gh", 1)

	leg := testLeg()
	leg.RunnableAt = now.Add(-10 * time.Minute) // waited long enough: spill is allowed
	if d := Rank(leg, []Candidate{busyHome, gh}, spillAfter, now); d.Action != Claim || d.ProviderID != "gh" {
		t.Fatalf("original leg: %+v", d)
	}
	// A retry or requeue sets a later runnable_at: the allowance starts again.
	leg.RunnableAt = now
	d := Rank(leg, []Candidate{busyHome, gh}, spillAfter, now)
	if d.Action != Wait || !d.WakeAt.Equal(now.Add(spillAfter)) {
		t.Fatalf("requeued leg: %+v, want wait until %v", d, now.Add(spillAfter))
	}
}

func TestRank_OverThresholdSortsLast(t *testing.T) {
	hi, lo, other := hosted("hi", 1), hosted("lo", 1), hosted("other", 1)
	hi.Priority, lo.Priority, other.Priority = 10, 1, 1
	hi.OverThreshold = true

	d := Rank(testLeg(), []Candidate{hi, lo, other}, 0, now)
	if d.Order[2] != "hi" {
		t.Fatalf("over-threshold provider is not last: %v", d.Order)
	}
	// Past its threshold the high-priority provider is no longer the home, so reaching
	// another metered provider is a spill and waits for spill_after.
	leg := testLeg()
	leg.RunnableAt = now
	if got := Rank(leg, []Candidate{hi, lo, other}, time.Minute, now); got.Action != Claim || got.ProviderID != d.Order[0] {
		t.Fatalf("decision = %+v, want claim on the new home %s", got, d.Order[0])
	}
	// When everyone is over, priority decides again.
	lo.OverThreshold, other.OverThreshold = true, true
	d = Rank(testLeg(), []Candidate{hi, lo, other}, 0, now)
	if d.Order[0] != "hi" {
		t.Fatalf("all over threshold, order = %v", d.Order)
	}
	// An over-threshold provider still runs the leg when it is the only one free.
	lo.FreeNow, other.FreeNow = false, false
	if d := Rank(leg, []Candidate{hi, lo, other}, 0, now); d.Action != Claim || d.ProviderID != "hi" {
		t.Fatalf("decision = %+v", d)
	}
}

func TestRank_SecretRaisesMinTrust(t *testing.T) {
	tests := []struct {
		name         string
		project, job int
		secrets      []int
		want         int
	}{
		{"no secrets", hostedCI, hostedCI, nil, hostedCI},
		{"project dominates", privateVM, hostedCI, []int{hostedCI}, privateVM},
		{"job dominates", hostedCI, privateVM, nil, privateVM},
		{"secret dominates", hostedCI, hostedCI, []int{hostedCI, local}, local},
		{"any one secret raises it", hostedCI, privateVM, []int{hostedCI, hostedCI, local, privateVM}, local},
	}
	for _, tc := range tests {
		if got := RequiredTrust(tc.project, tc.job, tc.secrets); got != tc.want {
			t.Errorf("%s: RequiredTrust = %d, want %d", tc.name, got, tc.want)
		}
	}

	// A hosted provider is fine for a plain job but loses a job whose secret needs local.
	gh := hosted("gh", 1)
	mac := worker("mac-1")
	leg := testLeg()
	leg.MinTrust = RequiredTrust(hostedCI, hostedCI, nil)
	if d := Rank(leg, []Candidate{gh, mac}, 0, now); len(d.Order) != 2 {
		t.Fatalf("plain job order = %v", d.Order)
	}
	leg.MinTrust = RequiredTrust(hostedCI, hostedCI, []int{local})
	d := Rank(leg, []Candidate{gh, mac}, 0, now)
	if !slices.Equal(d.Order, []string{"mac-1"}) || d.ProviderID != "mac-1" {
		t.Fatalf("secret job decision = %+v", d)
	}
}

func TestRank_NoFreeProviderWaits(t *testing.T) {
	a, b := worker("a"), hosted("b", 1)
	a.FreeNow, b.FreeNow = false, false
	d := Rank(testLeg(), []Candidate{a, b}, time.Minute, now)
	if d.Action != Wait || d.ProviderID != "" || !d.WakeAt.IsZero() || len(d.Order) != 2 {
		t.Fatalf("decision = %+v", d)
	}
	if d := Rank(testLeg(), nil, time.Minute, now); d.Action != Wait || len(d.Order) != 0 {
		t.Fatalf("no candidates: %+v", d)
	}
}

func TestRank_SatisfiableSourceRequestsEnsure(t *testing.T) {
	gh := hosted("gh", 1)
	gh.Source = Satisfiable
	d := Rank(testLeg(), []Candidate{gh}, 0, now)
	if d.Action != EnsureSource || d.ProviderID != "gh" || d.Platform != linuxArm {
		t.Fatalf("decision = %+v", d)
	}
}

func TestRank_Deterministic(t *testing.T) {
	var cands []Candidate
	for i := range 9 {
		c := hosted(fmt.Sprintf("p%d", i), float64(i%3)) // ties on weight and priority
		c.Priority = i % 2
		c.FreeNow = i%4 != 0
		c.OverThreshold = i == 5
		if i%3 == 0 {
			c = worker(fmt.Sprintf("p%d", i))
			c.Platforms = append(c.Platforms, PlatformOffer{Platform: linuxAmd, Admitted: true})
		}
		cands = append(cands, c)
	}
	leg := testLeg()
	leg.Platforms = []Platform{linuxArm, linuxAmd}
	leg.RunnableAt = now.Add(-time.Second)
	want := Rank(leg, cands, time.Minute, now)

	rng := rand.New(rand.NewPCG(1, 2))
	for i := range 1000 {
		shuffled := slices.Clone(cands)
		rng.Shuffle(len(shuffled), func(a, b int) { shuffled[a], shuffled[b] = shuffled[b], shuffled[a] })
		if got := Rank(leg, shuffled, time.Minute, now); !reflect.DeepEqual(got, want) {
			t.Fatalf("iteration %d: %+v, want %+v", i, got, want)
		}
	}
}

func TestShardsRespectWorkerEligibilityAndPins(t *testing.T) {
	a, b, c := worker("a"), worker("b"), hosted("hosted", 1)
	a.Priority, b.Priority, c.Priority = 20, 10, 50
	leg := testLeg()
	rank := func() string { return Rank(leg, []Candidate{a, b, c}, 0, now).ProviderID }
	if rank() != c.ID {
		t.Fatal("ordinary job lost its preferred provider")
	}
	leg.Siblings = map[string]int{}
	if rank() != a.ID {
		t.Fatal("first shard must use the highest priority worker")
	}
	leg.Siblings[a.ID] = 1
	if rank() != b.ID {
		t.Fatal("second shard should prefer a free sibling worker")
	}
	b.Metered = true
	if rank() != a.ID {
		t.Fatal("spread must not spill onto a metered worker")
	}
	b.Metered = false
	leg.PinnedProvider = a.ID
	if rank() != a.ID {
		t.Fatal("pin ignored")
	}
	leg.PinnedProvider = ""
	b.FreeNow = false
	if rank() != a.ID {
		t.Fatal("no fallback to an available slot")
	}
	b.FreeNow = true
	b.Trust = hostedCI
	leg.MinTrust = privateVM
	if rank() != a.ID {
		t.Fatal("trust ignored")
	}
	leg.ExcludedProvider = a.ID
	if rank() != "" {
		t.Fatal("exclusion ignored")
	}
}
