package wire

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

// An earlier time sorts first even when its random bits are all ones and the
// later one's are all zeros, across millisecond, byte and decade boundaries.
func TestNewID_SortsByTime(t *testing.T) {
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	times := []time.Time{
		time.UnixMilli(0),
		base,
		base.Add(time.Millisecond),
		base.Add(255 * time.Millisecond),
		base.Add(256 * time.Millisecond),
		base.Add(time.Hour),
		base.AddDate(40, 0, 0),
		time.UnixMilli(1<<48 - 1),
	}
	ones := bytes.Repeat([]byte{0xff}, 10)
	zeros := make([]byte, 10)

	var prevHigh string // ID of the previous time with maximal random bits
	for i, tm := range times {
		low, err := NewID(tm, bytes.NewReader(zeros))
		if err != nil {
			t.Fatalf("NewID(%v): %v", tm, err)
		}
		high, err := NewID(tm, bytes.NewReader(ones))
		if err != nil {
			t.Fatalf("NewID(%v): %v", tm, err)
		}
		for _, id := range []string{low, high} {
			if len(id) != IDLen || strings.Trim(id, idAlphabet) != "" {
				t.Fatalf("NewID(%v) = %q: want %d chars of %q", tm, id, IDLen, idAlphabet)
			}
		}
		if !(low < high) {
			t.Fatalf("same ms: random bits do not order: %q !< %q", low, high)
		}
		if i > 0 && !(prevHigh < low) {
			t.Fatalf("%v sorts before %v: %q !< %q", times[i-1], tm, prevHigh, low)
		}
		prevHigh = high
	}

	// The ends of the range, worked out by hand: 128 bits in 26 base32
	// digits leave 3 bits for the first one.
	if id, _ := NewID(time.UnixMilli(0), bytes.NewReader(zeros)); id != strings.Repeat("0", 26) {
		t.Fatalf("min ID = %q", id)
	}
	if id, _ := NewID(time.UnixMilli(1<<48-1), bytes.NewReader(ones)); id != "7"+strings.Repeat("z", 25) {
		t.Fatalf("max ID = %q", id)
	}
	// 2^40 ms with zero random bits is 2^120 = 32^24: digit 24 from the
	// right, the second character, is 1.
	if id, _ := NewID(time.UnixMilli(1<<40), bytes.NewReader(zeros)); id != "01"+strings.Repeat("0", 24) {
		t.Fatalf("2^40 ms ID = %q", id)
	}

	if _, err := NewID(time.UnixMilli(-1), bytes.NewReader(ones)); err == nil {
		t.Fatal("NewID accepted a time before the epoch")
	}
	if _, err := NewID(base, bytes.NewReader(ones[:9])); err == nil {
		t.Fatal("NewID accepted 72 random bits")
	}
}
