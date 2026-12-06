package router_test

import (
	"testing"
	"time"

	"github.com/SaadoGit/ciproxy/internal/router"
)

func TestRankWakeableWorkers(t *testing.T) {
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	leg := router.Leg{
		Project:    "example-app",
		Job:        "fast",
		Platforms:  []router.Platform{{OS: "linux", Arch: "arm64"}},
		MinTrust:   1,
		RunnableAt: now,
	}

	sleeping := func(id string, prio, penalty int) router.Candidate {
		return router.Candidate{
			ID:          id,
			Trust:       2,
			Priority:    prio,
			Platforms:   []router.PlatformOffer{{Platform: router.Platform{OS: "linux", Arch: "arm64"}, Admitted: true}},
			Healthy:     true,
			IsWorker:    true,
			LastSeen:    now.Add(-10 * time.Minute), // stale: VM is stopped
			Wakeable:    true,
			NeedsWake:   true,
			WakePenalty: penalty,
			FreeNow:     false,
		}
	}
	awake := func(id string, prio int, free bool) router.Candidate {
		return router.Candidate{
			ID:        id,
			Trust:     2,
			Priority:  prio,
			Platforms: []router.PlatformOffer{{Platform: router.Platform{OS: "linux", Arch: "arm64"}, Admitted: true}},
			Healthy:   true,
			IsWorker:  true,
			LastSeen:  now.Add(-2 * time.Second),
			FreeNow:   free,
		}
	}

	t.Run("sleeping worker wakes when sole candidate", func(t *testing.T) {
		dec := router.Rank(leg, []router.Candidate{sleeping("vm-1", 110, 20)}, time.Minute, now)
		if dec.Action != router.Wake || dec.ProviderID != "vm-1" {
			t.Fatalf("got (%s, %s), want (wake, vm-1)", dec.Action, dec.ProviderID)
		}
	})

	t.Run("wake_penalty prefers awake worker when free", func(t *testing.T) {
		dec := router.Rank(leg, []router.Candidate{
			sleeping("vm-1", 110, 20), // effective 90
			awake("free-1", 100, true),
		}, time.Minute, now)
		if dec.Action != router.Claim || dec.ProviderID != "free-1" {
			t.Fatalf("got (%s, %s), want (claim, free-1)", dec.Action, dec.ProviderID)
		}
	})

	t.Run("wakes sleeping worker when higher-priority awake worker is busy", func(t *testing.T) {
		dec := router.Rank(leg, []router.Candidate{
			sleeping("vm-1", 110, 20), // effective 90
			awake("free-1", 100, false),
		}, time.Minute, now)
		if dec.Action != router.Wake || dec.ProviderID != "vm-1" {
			t.Fatalf("got (%s, %s), want (wake, vm-1)", dec.Action, dec.ProviderID)
		}
	})

	t.Run("zero wake_penalty wakes higher-priority worker over lower awake worker", func(t *testing.T) {
		dec := router.Rank(leg, []router.Candidate{
			sleeping("vm-1", 110, 0),
			awake("free-1", 100, true),
		}, time.Minute, now)
		if dec.Action != router.Wake || dec.ProviderID != "vm-1" {
			t.Fatalf("got (%s, %s), want (wake, vm-1)", dec.Action, dec.ProviderID)
		}
	})

	t.Run("cooling down sleeping worker is excluded", func(t *testing.T) {
		c := sleeping("vm-1", 110, 0)
		c.CooldownUntil = now.Add(time.Minute)
		dec := router.Rank(leg, []router.Candidate{c, awake("free-1", 100, true)}, time.Minute, now)
		if dec.Action != router.Claim || dec.ProviderID != "free-1" {
			t.Fatalf("got (%s, %s), want (claim, free-1)", dec.Action, dec.ProviderID)
		}
	})

	t.Run("disabled worker is never claimed or woken even when higher priority or pinned", func(t *testing.T) {
		dAwake := awake("vps-1", 100, true)
		dAwake.Disabled = true
		dSleep := sleeping("vm-1", 110, 0)
		dSleep.Disabled = true
		dec := router.Rank(leg, []router.Candidate{dSleep, dAwake, awake("mac-1", 10, true)}, time.Minute, now)
		if dec.Action != router.Claim || dec.ProviderID != "mac-1" {
			t.Fatalf("got (%s, %s), want (claim, mac-1)", dec.Action, dec.ProviderID)
		}
		pinned := leg
		pinned.PinnedProvider = "vps-1"
		dec2 := router.Rank(pinned, []router.Candidate{dAwake}, time.Minute, now)
		if dec2.Action != router.Wait || len(dec2.Order) != 0 {
			t.Fatalf("pinned disabled provider got %+v, want Wait with empty Order", dec2)
		}
	})
}
