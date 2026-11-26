package sysload

import (
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestParseCgroupUsageUsec(t *testing.T) {
	raw := []byte("usage_usec 12345678\nuser_usec 10000000\nsystem_usec 2345678\n")
	got, ok := parseCgroupUsageUsec(raw)
	if !ok || got != 12345678 {
		t.Fatalf("parseCgroupUsageUsec = (%d, %v), want (12345678, true)", got, ok)
	}
	if _, ok := parseCgroupUsageUsec([]byte("user_usec 10\n")); ok {
		t.Fatal("expected ok=false when usage_usec is absent")
	}
}

func TestEffectiveCgroupCPUs(t *testing.T) {
	cases := []struct {
		name   string
		raw    string
		numCPU int
		want   float64
	}{
		{"unlimited max", "max 100000\n", 4, 4},
		{"quota below host", "200000 100000\n", 8, 2},
		{"fractional quota", "50000 100000\n", 4, 0.5},
		{"quota above numCPU capped", "1600000 100000\n", 4, 4},
		{"malformed falls back", "bogus\n", 2, 2},
	}
	for _, tc := range cases {
		got := effectiveCgroupCPUs([]byte(tc.raw), tc.numCPU)
		if math.Abs(got-tc.want) > 1e-9 {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestCgroupCPUFraction_DeltaAndFallback(t *testing.T) {
	dir := t.TempDir()
	maxPath := filepath.Join(dir, "cpu.max")
	statPath := filepath.Join(dir, "cpu.stat")

	// Missing cpu.max (bare metal / KVM host) -> ok=false (falls back to /proc/loadavg).
	if _, ok := cgroupCPUFraction(maxPath, statPath, 4); ok {
		t.Fatal("expected ok=false when cpu.max is absent")
	}

	if err := os.WriteFile(maxPath, []byte("200000 100000\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(statPath, []byte("usage_usec 2500000\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Seed previous sample 1s ago at 2,000,000 usec -> 500,000 usec used over 1s
	// across 2 CPUs = 0.25 CPU fraction.
	cgroupMu.Lock()
	origPrev := cgroupPrev
	cgroupPrev = cgroupSample{usageUsec: 2_000_000, at: time.Now().Add(-time.Second)}
	cgroupMu.Unlock()
	t.Cleanup(func() {
		cgroupMu.Lock()
		cgroupPrev = origPrev
		cgroupMu.Unlock()
	})

	frac, ok := cgroupCPUFraction(maxPath, statPath, 8)
	if !ok {
		t.Fatal("expected ok=true when cpu.max and cpu.stat exist")
	}
	if frac < 0.20 || frac > 0.30 {
		t.Fatalf("cgroupCPUFraction = %.3f, want ~0.25", frac)
	}
}
