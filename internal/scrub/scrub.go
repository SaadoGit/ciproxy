// Package scrub replaces secret values in a byte stream with Mask (DESIGN
// §6.3, invariant I8).
//
// Each secret is matched in its raw form, its URL-encoded forms and its
// standard and URL-safe base64 forms. The base64 forms are matched at all
// three alignments, so a secret embedded in a longer base64 stream is caught
// too. Other encodings and transformed values are out of scope (§6.3).
//
// The Redactor is a streaming, resumable filter (§5.5). Its output is a pure
// function of the whole input: the same for any chunking, and the same for a
// fresh Redactor started at a settled offset. Package scrub does no IO of its
// own except through Writer, and it reads no clock.
package scrub

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"io"
	"net/url"
	"slices"
)

// Mask replaces every match.
const Mask = "***"

// MinSecretLen is the length under which a secret cannot be configured
// (§6.3): a short value would garble ordinary logs.
const MinSecretLen = 6

// Redactor redacts a set of secrets from a stream. It is not safe for
// concurrent use; Fresh gives each goroutine its own.
//
// Matches are every occurrence of every form of every secret. Occurrences
// that overlap are merged and replaced by a single Mask, so a secret that
// partly overlaps another cannot leave its tail behind.
type Redactor struct {
	needles [][]byte // immutable after New, shared by Fresh clones

	buf      []byte // input not yet emitted: the held-back tail
	consumed int64  // input bytes fed since the start
	settled  int64  // input bytes whose output has been emitted
}

// New returns a Redactor for secrets. Empty values are ignored, so an empty
// set is a pass-through. A value shorter than MinSecretLen is an error: it
// would be silently unprotected or would garble every log.
func New(secrets ...string) (*Redactor, error) {
	seen := map[string]bool{}
	var needles [][]byte
	add := func(s string) {
		if s != "" && !seen[s] {
			seen[s] = true
			needles = append(needles, []byte(s))
		}
	}
	for _, s := range secrets {
		if s == "" {
			continue
		}
		if len(s) < MinSecretLen {
			return nil, fmt.Errorf("scrub: secret shorter than %d bytes", MinSecretLen)
		}
		add(s)
		add(url.QueryEscape(s))
		add(url.PathEscape(s))
		for _, n := range base64Needles([]byte(s)) {
			add(string(n))
		}
	}
	return &Redactor{needles: needles}, nil
}

// base64Needles returns the strings a secret leaves in a base64 stream
// (standard and URL-safe alphabets, padded or not). A secret that starts at
// byte k of a 3-byte group encodes to characters of which only those lying
// wholly inside the secret are determined by it: the needle is that span.
// Where the secret ends the stream, the complete tail (with or without
// padding) is a longer needle, so the final partial character is redacted too.
func base64Needles(secret []byte) [][]byte {
	var out [][]byte
	n := len(secret)
	for k := 0; k < 3; k++ {
		padded := append(make([]byte, k), secret...) // k unknown bytes before the secret
		first := (8*k + 5) / 6                       // first char wholly inside the secret
		last := 8 * (k + n) / 6                      // end of the last such char
		for _, enc := range []*base64.Encoding{base64.RawStdEncoding, base64.RawURLEncoding} {
			out = append(out, []byte(enc.EncodeToString(padded)[first:last]))
		}
		for _, enc := range []*base64.Encoding{
			base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding,
		} {
			out = append(out, []byte(enc.EncodeToString(padded)[first:]))
		}
	}
	return out
}

// Fresh returns a Redactor over the same secrets with no input history. It is
// the "fresh redactor started at a settled offset" of §5.5.
func (r *Redactor) Fresh() *Redactor {
	return &Redactor{needles: r.needles}
}

// Consumed is the number of input bytes fed since the start.
func (r *Redactor) Consumed() int64 { return r.consumed }

// Settled is the number of input bytes whose output has been emitted: every
// byte before the held-back tail. It is a cut point that falls only outside
// a match, so a Fresh redactor fed the input from this offset emits exactly
// the continuation of this one (§5.5).
func (r *Redactor) Settled() int64 { return r.settled }

// Feed adds p to the stream and appends the output that is now certain to dst.
// Bytes that could be the beginning of a match are held back until more input
// decides them (or Flush).
func (r *Redactor) Feed(dst, p []byte) []byte {
	r.consumed += int64(len(p))
	if len(r.needles) == 0 {
		r.settled = r.consumed
		return append(dst, p...)
	}
	r.buf = append(r.buf, p...)
	return r.drain(dst, false)
}

// Flush ends the stream: it appends the held-back tail (redacted, but with no
// possible match left to wait for) and leaves the Redactor empty. Input fed
// afterwards continues at a settled offset.
func (r *Redactor) Flush(dst []byte) []byte {
	if len(r.needles) == 0 {
		return dst
	}
	return r.drain(dst, true)
}

type span struct{ start, end int }

// drain emits the redacted prefix of buf that no present or future match can
// straddle. With final, all of buf.
func (r *Redactor) drain(dst []byte, final bool) []byte {
	comps := r.components()
	cut := len(r.buf)
	if !final {
		cut = r.holdStart()
		// A cut strictly inside a (merged) match would split it.
		for _, c := range comps {
			if c.start < cut && cut < c.end {
				cut = c.start
				break
			}
		}
	}
	pos := 0
	for _, c := range comps {
		if c.end > cut {
			break
		}
		dst = append(dst, r.buf[pos:c.start]...)
		dst = append(dst, Mask...)
		pos = c.end
	}
	dst = append(dst, r.buf[pos:cut]...)
	r.buf = append(r.buf[:0], r.buf[cut:]...)
	r.settled += int64(cut)
	return dst
}

// components returns the occurrences of every needle in buf, with overlapping
// ones merged, in order.
func (r *Redactor) components() []span {
	var occ []span
	for _, n := range r.needles {
		for from := 0; from < len(r.buf); {
			i := bytes.Index(r.buf[from:], n)
			if i < 0 {
				break
			}
			occ = append(occ, span{from + i, from + i + len(n)})
			from += i + 1
		}
	}
	if len(occ) == 0 {
		return nil
	}
	slices.SortFunc(occ, func(a, b span) int { return a.start - b.start })
	merged := occ[:1]
	for _, o := range occ[1:] {
		last := &merged[len(merged)-1]
		if o.start < last.end {
			last.end = max(last.end, o.end)
		} else {
			merged = append(merged, o)
		}
	}
	return merged
}

// holdStart is the first position of buf from which the rest of buf is a
// proper prefix of some needle: a match that more input could complete. It is
// len(buf) when there is none.
func (r *Redactor) holdStart() int {
	best := len(r.buf)
	for _, n := range r.needles {
		for l := min(len(n)-1, len(r.buf)); l >= 1 && len(r.buf)-l < best; l-- {
			if bytes.HasSuffix(r.buf, n[:l]) {
				best = len(r.buf) - l
				break
			}
		}
	}
	return best
}

// Writer redacts everything written through it before passing it to the
// underlying writer (§6.3: the worker's output pipe). Close flushes the
// held-back tail; it does not close the underlying writer.
type Writer struct {
	w   io.Writer
	r   *Redactor
	buf []byte
	err error
}

// NewWriter returns a Writer to w that redacts secrets. With no secrets it
// passes everything through.
func NewWriter(w io.Writer, secrets ...string) (*Writer, error) {
	r, err := New(secrets...)
	if err != nil {
		return nil, err
	}
	return &Writer{w: w, r: r}, nil
}

// Write consumes all of p (bytes that may begin a match are held back) and
// writes the redacted output. After an error from the underlying writer every
// later call returns that error.
func (w *Writer) Write(p []byte) (int, error) {
	if w.err != nil {
		return 0, w.err
	}
	w.buf = w.r.Feed(w.buf[:0], p)
	if err := w.emit(); err != nil {
		return 0, err
	}
	return len(p), nil
}

// Close writes the held-back tail.
func (w *Writer) Close() error {
	if w.err != nil {
		return w.err
	}
	w.buf = w.r.Flush(w.buf[:0])
	return w.emit()
}

func (w *Writer) emit() error {
	if len(w.buf) == 0 {
		return nil
	}
	if _, err := w.w.Write(w.buf); err != nil {
		w.err = err
		return err
	}
	return nil
}
