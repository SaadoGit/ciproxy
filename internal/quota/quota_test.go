package quota

import (
	"testing"
	"time"
)

func utc(y int, m time.Month, d, h, mi int) time.Time {
	return time.Date(y, m, d, h, mi, 0, 0, time.UTC)
}

func TestPeriod_RolloverOnResetDay(t *testing.T) {
	tests := []struct {
		name       string
		now        time.Time
		resetDay   int
		start, end time.Time
	}{
		{"mid period", utc(2026, 3, 20, 12, 0), 15, utc(2026, 3, 15, 0, 0), utc(2026, 4, 15, 0, 0)},
		{"before reset day belongs to previous month", utc(2026, 3, 10, 12, 0), 15, utc(2026, 2, 15, 0, 0), utc(2026, 3, 15, 0, 0)},
		{"exactly at reset instant starts the new period", utc(2026, 3, 15, 0, 0), 15, utc(2026, 3, 15, 0, 0), utc(2026, 4, 15, 0, 0)},
		{"one minute before reset is still old period", utc(2026, 3, 14, 23, 59), 15, utc(2026, 2, 15, 0, 0), utc(2026, 3, 15, 0, 0)},
		{"reset day 1 first instant", utc(2026, 5, 1, 0, 0), 1, utc(2026, 5, 1, 0, 0), utc(2026, 6, 1, 0, 0)},
		{"year boundary forward", utc(2026, 12, 20, 0, 0), 15, utc(2026, 12, 15, 0, 0), utc(2027, 1, 15, 0, 0)},
		{"year boundary backward", utc(2027, 1, 3, 0, 0), 15, utc(2026, 12, 15, 0, 0), utc(2027, 1, 15, 0, 0)},
		{"reset day 28 in February", utc(2027, 2, 28, 0, 0), 28, utc(2027, 2, 28, 0, 0), utc(2027, 3, 28, 0, 0)},
		{"reset day 28, day before in February", utc(2027, 2, 27, 23, 0), 28, utc(2027, 1, 28, 0, 0), utc(2027, 2, 28, 0, 0)},
		{"reset day 28 leap February", utc(2028, 2, 29, 0, 0), 28, utc(2028, 2, 28, 0, 0), utc(2028, 3, 28, 0, 0)},
		{"reset day 28 end of January spans February", utc(2027, 1, 31, 0, 0), 28, utc(2027, 1, 28, 0, 0), utc(2027, 2, 28, 0, 0)},
		{"non-UTC input is converted", time.Date(2026, 3, 15, 1, 0, 0, 0, time.FixedZone("x", 2*3600)), 15, utc(2026, 2, 15, 0, 0), utc(2026, 3, 15, 0, 0)},
		{"out-of-range reset day clamps to 28", utc(2027, 2, 28, 0, 0), 31, utc(2027, 2, 28, 0, 0), utc(2027, 3, 28, 0, 0)},
		{"zero reset day clamps to 1", utc(2026, 5, 2, 0, 0), 0, utc(2026, 5, 1, 0, 0), utc(2026, 6, 1, 0, 0)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			start, end := Period(tc.now, tc.resetDay)
			if !start.Equal(tc.start) || !end.Equal(tc.end) {
				t.Fatalf("Period(%v, %d) = [%v, %v), want [%v, %v)", tc.now, tc.resetDay, start, end, tc.start, tc.end)
			}
			if start.Location() != time.UTC || end.Location() != time.UTC {
				t.Fatalf("period is not in UTC: %v %v", start.Location(), end.Location())
			}
		})
	}
}

func TestPeriod_ContainsNowAndTilesWithoutGaps(t *testing.T) {
	now := utc(2026, 1, 1, 0, 0)
	for range 24 * 31 * 14 { // hourly across 14 months, every reset day
		for day := 1; day <= 28; day += 9 {
			start, end := Period(now, day)
			if now.Before(start) || !now.Before(end) {
				t.Fatalf("%v not in [%v, %v) for reset day %d", now, start, end, day)
			}
			next, _ := Period(end, day)
			if !next.Equal(end) {
				t.Fatalf("period after %v starts %v, want contiguous", end, next)
			}
		}
		now = now.Add(time.Hour)
	}
}

func TestLedger_AdmissionInequality(t *testing.T) {
	tests := []struct {
		name                     string
		used, reserved, est, lim float64
		want                     bool
	}{
		{"well under", 10, 5, 5, 100, true},
		{"exactly at the limit admits", 90, 5, 5, 100, true},
		{"one over refuses", 90, 5, 5.01, 100, false},
		{"reserved counts", 50, 50, 1, 100, false},
		{"used alone at limit, zero est", 100, 0, 0, 100, true},
		{"used alone at limit, any est", 100, 0, 0.5, 100, false},
		{"zero limit refuses any work", 0, 0, 1, 0, false},
		{"fractional exact", 0.5, 0.25, 0.25, 1, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := Admit(tc.used, tc.reserved, tc.est, tc.lim); got != tc.want {
				t.Fatalf("Admit(%v,%v,%v,%v) = %v, want %v", tc.used, tc.reserved, tc.est, tc.lim, got, tc.want)
			}
		})
	}
}

func TestLedger_OverageRecorded(t *testing.T) {
	tests := []struct {
		name                  string
		used, reserved, limit float64
		want                  float64
	}{
		{"under the limit is zero", 40, 10, 100, 0},
		{"exactly at the limit is zero", 90, 10, 100, 0},
		{"used past the limit", 130, 0, 100, 30},
		{"reservation pushes past", 90, 25, 100, 15},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := Overage(tc.used, tc.reserved, tc.limit); got != tc.want {
				t.Fatalf("Overage = %v, want %v", got, tc.want)
			}
		})
	}

	// An admitted job can overrun its estimate: admission passed, billing then
	// exceeds the limit, and the overage is visible rather than clamped away.
	used, est, limit := 90.0, 5.0, 100.0
	if !Admit(used, 0, est, limit) {
		t.Fatal("job should be admitted")
	}
	used += Billed(12*time.Minute, 1)
	if got := Overage(used, 0, limit); got != 2 {
		t.Fatalf("overage after overrun = %v, want 2", got)
	}
}

func TestBilled_CeilTimesWeight(t *testing.T) {
	tests := []struct {
		name   string
		wall   time.Duration
		weight float64
		want   float64
	}{
		{"zero duration", 0, 10, 0},
		{"negative duration", -time.Second, 10, 0},
		{"one nanosecond rounds up", time.Nanosecond, 1, 1},
		{"61s is two minutes", 61 * time.Second, 1, 2},
		{"61s weighted", 61 * time.Second, 10, 20},
		{"exact minute boundary", time.Minute, 1, 1},
		{"exact boundary weighted", 3 * time.Minute, 2, 6},
		{"just past the boundary", 3*time.Minute + time.Millisecond, 2, 8},
		{"59s is one minute", 59 * time.Second, 1, 1},
		{"unmetered weight zero", 5 * time.Minute, 0, 0},
		{"fractional weight", 90 * time.Second, 0.5, 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := Billed(tc.wall, tc.weight); got != tc.want {
				t.Fatalf("Billed(%v, %v) = %v, want %v", tc.wall, tc.weight, got, tc.want)
			}
		})
	}
}

func TestWeight(t *testing.T) {
	w := map[string]float64{"macos": 10, "macos/amd64": 12, "windows": 2}
	tests := []struct {
		os, arch string
		want     float64
	}{
		{"macos", "amd64", 12}, // os/arch wins
		{"macos", "arm64", 10}, // falls back to os
		{"windows", "amd64", 2},
		{"linux", "amd64", 1}, // default
	}
	for _, tc := range tests {
		if got := Weight(w, tc.os, tc.arch); got != tc.want {
			t.Errorf("Weight(%s/%s) = %v, want %v", tc.os, tc.arch, got, tc.want)
		}
	}
	if got := Weight(nil, "linux", "arm64"); got != 1 {
		t.Errorf("Weight(nil) = %v, want 1", got)
	}
	if got := Weight(map[string]float64{"linux": 0}, "linux", "arm64"); got != 0 {
		t.Errorf("an explicit zero weight must be honoured, got %v", got)
	}
}

func TestEst(t *testing.T) {
	tests := []struct {
		name     string
		last     time.Duration
		haveLast bool
		timeout  time.Duration
		weight   float64
		want     float64
	}{
		{"last passed attempt wins", 4 * time.Minute, true, 30 * time.Minute, 1, 4},
		{"last weighted", 4 * time.Minute, true, 30 * time.Minute, 10, 40},
		{"no history, long timeout capped at 10m", 0, false, 30 * time.Minute, 1, 10},
		{"no history, short timeout", 0, false, 3 * time.Minute, 2, 6},
		{"a zero last duration is still history", 0, true, 30 * time.Minute, 1, 0},
		{"partial minute rounds up like billing", 61 * time.Second, true, 30 * time.Minute, 2, 4},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := Est(tc.last, tc.haveLast, tc.timeout, tc.weight); got != tc.want {
				t.Fatalf("Est = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestOverThreshold(t *testing.T) {
	tests := []struct {
		name                             string
		used, reserved, limit, threshold float64
		want                             bool
	}{
		{"below", 50, 10, 100, 0.8, false},
		{"exactly at threshold", 70, 10, 100, 0.8, true},
		{"above", 90, 0, 100, 0.8, true},
		{"reserved counts", 40, 45, 100, 0.8, true},
		{"zero limit is always over", 0, 0, 0, 0.8, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := OverThreshold(tc.used, tc.reserved, tc.limit, tc.threshold); got != tc.want {
				t.Fatalf("OverThreshold = %v, want %v", got, tc.want)
			}
		})
	}
}
