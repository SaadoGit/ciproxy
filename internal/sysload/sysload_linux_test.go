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

	// Missing cpu.max (bare metal / KVM host) -> ok=false (falls back to /proc/stat).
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

func TestParseProcStatCPU(t *testing.T) {
	// Include guest (500) and guest_nice (600) to prove they are NOT double-counted in total.
	raw := []byte("cpu  100 10 40 700 100 20 20 10 500 600\ncpu0 50 5 20 350 50 10 10 5 250 300\n")
	got, ok := parseProcStatCPU(raw)
	if !ok || !got.valid {
		t.Fatalf("parseProcStatCPU failed: %+v", got)
	}
	// total = 100+10+40+700+100+20+20+10 = 1000; idle = 700+100 = 800.
	if got.total != 1000 || got.idle != 800 {
		t.Fatalf("parseProcStatCPU = (total=%d, idle=%d), want (1000, 800)", got.total, got.idle)
	}
	if _, ok := parseProcStatCPU([]byte("intr 1234\n")); ok {
		t.Fatal("expected ok=false when cpu line is absent")
	}
}

func TestProcStatCPUFraction_Delta(t *testing.T) {
	dir := t.TempDir()
	statPath := filepath.Join(dir, "stat")

	procStatMu.Lock()
	origPrev := procStatPrev
	procStatPrev = procStatSample{total: 1000, idle: 800, valid: true}
	procStatMu.Unlock()
	t.Cleanup(func() {
		procStatMu.Lock()
		procStatPrev = origPrev
		procStatMu.Unlock()
	})

	// Delta: total +400 (user +100, idle +200, iowait +100) -> busy = 100/400 = 0.25.
	if err := os.WriteFile(statPath, []byte("cpu  200 10 40 900 200 20 20 10 0 0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := procStatCPUFraction(statPath)
	if err != nil {
		t.Fatalf("procStatCPUFraction: %v", err)
	}
	if math.Abs(got-0.25) > 1e-9 {
		t.Fatalf("procStatCPUFraction = %.6f, want 0.25", got)
	}

	// Next delta: 100% idle (total +200, idle +200) -> busy = 0.0 (immediate drop, no loadavg lag).
	if err := os.WriteFile(statPath, []byte("cpu  200 10 40 1100 200 20 20 10 0 0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err = procStatCPUFraction(statPath)
	if err != nil {
		t.Fatalf("procStatCPUFraction idle: %v", err)
	}
	if got != 0 {
		t.Fatalf("procStatCPUFraction idle = %.6f, want 0", got)
	}

	// Next delta: 100% busy (total +300, system +300, idle +0) -> busy = 1.0.
	if err := os.WriteFile(statPath, []byte("cpu  200 10 340 1100 200 20 20 10 0 0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err = procStatCPUFraction(statPath)
	if err != nil {
		t.Fatalf("procStatCPUFraction busy: %v", err)
	}
	if math.Abs(got-1.0) > 1e-9 {
		t.Fatalf("procStatCPUFraction busy = %.6f, want 1.0", got)
	}
}
