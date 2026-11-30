package router

import (
	"testing"
	"time"
)

// R6-7: docker_only workers take only container jobs, and only while Docker is
// available; a fallback: native container job (HasContainer without Docker)
// runs on Docker and non-Docker workers alike.

func TestRank_DockerOnly(t *testing.T) {
	tests := []struct {
		name   string
		leg    func(*Leg)
		cand   func(*Candidate)
		wantIn bool
	}{
		{"docker_only rejects a native job", func(*Leg) {}, func(c *Candidate) { c.Docker, c.DockerOnly = true, true }, false},
		{"docker_only accepts a container job", func(l *Leg) { l.Docker, l.HasContainer = true, true }, func(c *Candidate) { c.Docker, c.DockerOnly = true, true }, true},
		{"docker_only accepts a fallback-native container job", func(l *Leg) { l.HasContainer = true }, func(c *Candidate) { c.Docker, c.DockerOnly = true, true }, true},
		{"docker_only without docker rejects a container job", func(l *Leg) { l.Docker, l.HasContainer = true, true }, func(c *Candidate) { c.DockerOnly = true }, false},
		{"docker_only without docker rejects a fallback-native container job", func(l *Leg) { l.HasContainer = true }, func(c *Candidate) { c.DockerOnly = true }, false},
		{"docker_only rejects a requires.docker job without a container", func(l *Leg) { l.Docker = true }, func(c *Candidate) { c.Docker, c.DockerOnly = true, true }, false},
		{"plain docker worker still accepts a native job", func(*Leg) {}, func(c *Candidate) { c.Docker = true }, true},
		{"fallback-native container job runs on a non-docker worker", func(l *Leg) { l.HasContainer = true }, func(*Candidate) {}, true},
		{"strict container job refuses a non-docker worker", func(l *Leg) { l.Docker, l.HasContainer = true, true }, func(*Candidate) {}, false},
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
		})
	}
}

func TestRank_FallbackNativeRoutesToBothKinds(t *testing.T) {
	leg := testLeg()
	leg.HasContainer = true // fallback: native, so leg.Docker stays false

	dockerOnly := worker("docker-1")
	dockerOnly.Docker, dockerOnly.DockerOnly, dockerOnly.Priority = true, true, 200
	native := worker("native-1")
	native.Priority = 100

	t.Run("prefers the higher-priority docker_only worker", func(t *testing.T) {
		d := Rank(leg, []Candidate{native, dockerOnly}, 0, now)
		if d.Action != Claim || d.ProviderID != "docker-1" {
			t.Fatalf("got (%s, %s), want (claim, docker-1); order %v", d.Action, d.ProviderID, d.Order)
		}
	})
	t.Run("falls back to the non-docker worker when docker_only is busy", func(t *testing.T) {
		busy := dockerOnly
		busy.FreeNow = false
		d := Rank(leg, []Candidate{busy, native}, 0, now)
		if d.Action != Claim || d.ProviderID != "native-1" {
			t.Fatalf("got (%s, %s), want (claim, native-1); order %v", d.Action, d.ProviderID, d.Order)
		}
	})
	t.Run("routes to the non-docker worker when no docker worker exists", func(t *testing.T) {
		d := Rank(leg, []Candidate{native}, 0, now)
		if d.Action != Claim || d.ProviderID != "native-1" {
			t.Fatalf("got (%s, %s), want (claim, native-1)", d.Action, d.ProviderID)
		}
	})
	t.Run("routes to the docker_only worker alone", func(t *testing.T) {
		d := Rank(leg, []Candidate{dockerOnly}, 0, now)
		if d.Action != Claim || d.ProviderID != "docker-1" {
			t.Fatalf("got (%s, %s), want (claim, docker-1)", d.Action, d.ProviderID)
		}
	})
}

func TestRank_NativeJobNeverReachesDockerOnly(t *testing.T) {
	leg := testLeg() // no container
	dockerOnly := worker("docker-1")
	dockerOnly.Docker, dockerOnly.DockerOnly, dockerOnly.Priority = true, true, 200
	native := worker("native-1")
	native.Priority = 100

	d := Rank(leg, []Candidate{dockerOnly, native}, 0, now)
	if d.Action != Claim || d.ProviderID != "native-1" {
		t.Fatalf("got (%s, %s), want (claim, native-1); order %v", d.Action, d.ProviderID, d.Order)
	}
	d = Rank(leg, []Candidate{dockerOnly}, 0, now)
	if d.Action != Wait || len(d.Order) != 0 {
		t.Fatalf("docker_only alone: got (%s, order %v), want (wait, empty)", d.Action, d.Order)
	}
}

func TestRank_SleepingDockerOnlyWakesOnlyForContainerJobs(t *testing.T) {
	sleeping := worker("vm-1")
	sleeping.Docker, sleeping.DockerOnly = true, true
	sleeping.Wakeable, sleeping.NeedsWake, sleeping.FreeNow = true, true, false
	sleeping.LastSeen = now.Add(-time.Hour)

	native := testLeg()
	if d := Rank(native, []Candidate{sleeping}, 0, now); d.Action != Wait || len(d.Order) != 0 {
		t.Fatalf("native job: got (%s, order %v), want (wait, empty)", d.Action, d.Order)
	}
	container := testLeg()
	container.HasContainer = true
	if d := Rank(container, []Candidate{sleeping}, 0, now); d.Action != Wake || d.ProviderID != "vm-1" {
		t.Fatalf("container job: got (%s, %s), want (wake, vm-1)", d.Action, d.ProviderID)
	}
}

// R6-9: a Windows worker whose Docker daemon runs Linux containers offers
// linux/amd64 to container legs only.
func TestRank_ContainerOnlyOffer(t *testing.T) {
	windowsAmd := Platform{"windows", "amd64"}
	host := func(docker bool) Candidate {
		c := worker("win-1")
		c.Docker = docker
		c.Platforms = []PlatformOffer{
			{Platform: windowsAmd, Admitted: true},
			{Platform: linuxAmd, Admitted: true, ContainerOnly: true},
		}
		return c
	}
	leg := func(platforms []Platform, container, strict bool) Leg {
		l := testLeg()
		l.Platforms, l.HasContainer, l.Docker = platforms, container, strict
		return l
	}
	tests := []struct {
		name   string
		leg    Leg
		docker bool
		want   Platform
		wantOK bool
	}{
		{"strict container job takes the daemon platform", leg([]Platform{linuxAmd}, true, true), true, linuxAmd, true},
		{"fallback-native container job takes it too", leg([]Platform{linuxAmd}, true, false), true, linuxAmd, true},
		{"native job never takes it", leg([]Platform{linuxAmd}, false, false), true, Platform{}, false},
		{"not while Docker is down", leg([]Platform{linuxAmd}, true, false), false, Platform{}, false},
		{"a platform-free container job stays on the host", leg(nil, true, true), true, windowsAmd, true},
		{"a native host job is unaffected", leg([]Platform{windowsAmd}, false, false), true, windowsAmd, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d := Rank(tc.leg, []Candidate{host(tc.docker)}, 0, now)
			if !tc.wantOK {
				if d.Action != Wait || len(d.Order) != 0 {
					t.Fatalf("got (%s, order %v), want (wait, empty)", d.Action, d.Order)
				}
				return
			}
			if d.Action != Claim || d.Platform != tc.want {
				t.Fatalf("got (%s, %v), want (claim, %v)", d.Action, d.Platform, tc.want)
			}
		})
	}
}
