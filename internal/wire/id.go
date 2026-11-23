package wire

import (
	"encoding/binary"
	"fmt"
	"io"
	"time"
)

// idAlphabet is Crockford base32 in lower case: ASCII order equals digit
// order, so string order of IDs is numeric order.
const idAlphabet = "0123456789abcdefghjkmnpqrstvwxyz"

// IDLen is the length of every ID NewID returns.
const IDLen = 26

// NewID returns a 26-char time-sortable ID (§2.3): 48 bits of unix
// milliseconds from t, then 80 bits read from r, as base32. IDs from
// different milliseconds sort by time; within one millisecond their order is
// random. Run, leg, attempt and boot IDs all use it; the caller passes its
// clock and crypto/rand.Reader.
func NewID(t time.Time, r io.Reader) (string, error) {
	ms := t.UnixMilli()
	if ms < 0 || ms >= 1<<48 {
		return "", fmt.Errorf("wire: time %v outside the 48-bit millisecond range", t)
	}
	var rnd [10]byte
	if _, err := io.ReadFull(r, rnd[:]); err != nil {
		return "", fmt.Errorf("wire: read random bits: %w", err)
	}
	// 128 bits as hi:lo, emitted 5 bits at a time from the low end. The
	// first character holds the top 3 bits (26 × 5 = 130).
	hi := uint64(ms)<<16 | uint64(rnd[0])<<8 | uint64(rnd[1])
	lo := binary.BigEndian.Uint64(rnd[2:])
	var out [IDLen]byte
	for i := IDLen - 1; i >= 0; i-- {
		out[i] = idAlphabet[lo&31]
		lo = lo>>5 | hi<<59
		hi >>= 5
	}
	return string(out[:]), nil
}
