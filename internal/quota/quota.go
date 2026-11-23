// Package quota is the pure arithmetic of the minutes ledger (DESIGN §4.4):
// billing periods, admission, overage, weights, billed and estimated minutes.
// It does no IO and reads no clock; every instant is a parameter. The store
// owns the rows these functions are applied to.
package quota

import "time"

// DefaultEstimate caps the estimate of a job that has never passed.
const DefaultEstimate = 10 * time.Minute

const maxResetDay = 28

// Period returns the billing period [start, end) in UTC that contains now.
// A period starts at 00:00 UTC on resetDay. resetDay is validated by config
// to 1–28; an out-of-range value is clamped so the result stays a valid period.
func Period(now time.Time, resetDay int) (start, end time.Time) {
	resetDay = min(max(resetDay, 1), maxResetDay)
	now = now.UTC()
	start = time.Date(now.Year(), now.Month(), resetDay, 0, 0, 0, 0, time.UTC)
	if now.Before(start) {
		start = start.AddDate(0, -1, 0)
	}
	return start, start.AddDate(0, 1, 0)
}

// Admit reports whether a job estimated at est fits: used + reserved + est ≤ limit.
func Admit(used, reserved, est, limit float64) bool {
	return used+reserved+est <= limit
}

// Overage is how far used + reserved exceeds limit, never negative.
func Overage(used, reserved, limit float64) float64 {
	return max(0, used+reserved-limit)
}

// Weight is the minute multiplier of a platform: weights["os/arch"], else
// weights[os], else 1.
func Weight(weights map[string]float64, os, arch string) float64 {
	if w, ok := weights[os+"/"+arch]; ok {
		return w
	}
	if w, ok := weights[os]; ok {
		return w
	}
	return 1
}

// Billed is ceil(wall minutes) × weight. A non-positive duration bills nothing.
func Billed(wall time.Duration, weight float64) float64 {
	if wall <= 0 {
		return 0
	}
	minutes := (wall + time.Minute - 1) / time.Minute
	return float64(minutes) * weight
}

// Est is the admission estimate in weighted minutes: the last passed duration
// when there is one, else min(jobTimeout, DefaultEstimate), rounded up to whole
// minutes like Billed so a reservation covers what the attempt will be billed.
func Est(last time.Duration, haveLast bool, jobTimeout time.Duration, weight float64) float64 {
	d := min(jobTimeout, DefaultEstimate)
	if haveLast {
		d = last
	}
	return Billed(d, weight)
}

// OverThreshold reports (used + reserved) / limit ≥ threshold. A limit that is
// not positive has nothing left, so it is always over.
func OverThreshold(used, reserved, limit, threshold float64) bool {
	if limit <= 0 {
		return true
	}
	return (used+reserved)/limit >= threshold
}
