package scrub

import (
	"bytes"
	"encoding/base64"
	"errors"
	"math/rand/v2"
	"net/url"
	"strings"
	"testing"
)

// fake builds an obviously fake secret at run time.
func fake(tag string) string { return "s3cr3t-" + tag + "-value" }

func mustNew(t testing.TB, secrets ...string) *Redactor {
	t.Helper()
	r, err := New(secrets...)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// run feeds chunks and flushes; it returns the whole output.
func run(r *Redactor, chunks ...string) string {
	var out []byte
	for _, c := range chunks {
		out = r.Feed(out, []byte(c))
	}
	return string(r.Flush(out))
}

func TestScrub_SecretSplitAcrossChunks(t *testing.T) {
	secret := fake("split")
	line := "before " + secret + " after\n"
	for cut := 0; cut <= len(line); cut++ {
		got := run(mustNew(t, secret), line[:cut], line[cut:])
		if want := "before *** after\n"; got != want {
			t.Fatalf("split at %d: got %q, want %q", cut, got, want)
		}
	}
	// Byte at a time, and nothing of the secret is ever emitted early.
	r := mustNew(t, secret)
	var out []byte
	for i := 0; i < len(line); i++ {
		out = r.Feed(out, []byte{line[i]})
		if strings.Contains(string(out), "s3cr3t") {
			t.Fatalf("secret prefix leaked after %d bytes: %q", i+1, out)
		}
	}
	if got := string(r.Flush(out)); got != "before *** after\n" {
		t.Fatalf("byte at a time: got %q", got)
	}
}

func TestScrub_Base64AndURLEncodedForms(t *testing.T) {
	secret := fake("forms") + "?&=/+ x" // needs escaping, and encodes with + and /
	r := mustNew(t, secret)

	forms := map[string]string{
		"raw":         secret,
		"query":       url.QueryEscape(secret),
		"path":        url.PathEscape(secret),
		"std":         base64.StdEncoding.EncodeToString([]byte(secret)),
		"std-raw":     base64.RawStdEncoding.EncodeToString([]byte(secret)),
		"url":         base64.URLEncoding.EncodeToString([]byte(secret)),
		"url-raw":     base64.RawURLEncoding.EncodeToString([]byte(secret)),
		"std-no-pad+": strings.TrimRight(base64.StdEncoding.EncodeToString([]byte(secret)), "="),
	}
	for name, form := range forms {
		got := run(r.Fresh(), "key=", form, ";")
		if got != "key=***;" {
			t.Errorf("%s: got %q", name, got)
		}
	}

	// Embedded in a longer base64 stream at each of the three alignments, on
	// both alphabets: the characters determined by the secret must be gone.
	for k := 0; k < 3; k++ {
		for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.URLEncoding} {
			stream := append(append([]byte(strings.Repeat("A", k)), secret...), "tail-bytes!"...)
			encoded := enc.EncodeToString(stream)
			got := run(r.Fresh(), encoded)
			first, last := (8*k+5)/6, 8*(k+len(secret))/6
			want := encoded[:first] + Mask + encoded[last:]
			if got != want {
				t.Errorf("alignment %d: got %q, want %q", k, got, want)
			}
			if !strings.Contains(got, Mask) || len(got) >= len(encoded) {
				t.Errorf("alignment %d: nothing redacted: %q", k, got)
			}
		}
	}
}

func TestScrub_OverlappingSecretsLeaveNoTail(t *testing.T) {
	a, b := "abcdefgh-one", "efgh-one-two"
	got := run(mustNew(t, a, b), "x abcdefgh-one-two y")
	if got != "x *** y" {
		t.Fatalf("got %q", got)
	}
}

func TestScrub_PassThroughAndValidation(t *testing.T) {
	r := mustNew(t)
	if got := run(r, "plain ", "text"); got != "plain text" || r.Settled() != 10 {
		t.Fatalf("pass-through got %q settled %d", got, r.Settled())
	}
	r = mustNew(t, "", "")
	if got := run(r, "x"); got != "x" {
		t.Fatalf("empty secrets: got %q", got)
	}
	if _, err := New("short"); err == nil {
		t.Fatal("5-byte secret accepted")
	}
}

func TestScrub_Writer(t *testing.T) {
	secret := fake("writer")
	var sink bytes.Buffer
	w, err := NewWriter(&sink, secret)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"a ", secret[:5], secret[5:], " b ", secret[:4]} {
		if n, err := w.Write([]byte(p)); n != len(p) || err != nil {
			t.Fatalf("Write(%q) = %d, %v", p, n, err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if got, want := sink.String(), "a *** b "+secret[:4]; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, errors.New("sink closed") }

func TestScrub_WriterErrorIsSticky(t *testing.T) {
	w, _ := NewWriter(failWriter{}, fake("sticky"))
	if _, err := w.Write([]byte("hello")); err == nil {
		t.Fatal("expected the sink error")
	}
	if _, err := w.Write([]byte("again")); err == nil {
		t.Fatal("error not sticky")
	}
}

// randomInput mixes noise with secrets in every form, and with truncated
// secrets, so matches straddle chunk boundaries and each other.
func randomInput(rng *rand.Rand, secrets []string) string {
	var pieces []string
	for _, s := range secrets {
		pieces = append(pieces,
			s, s[:len(s)/2], s[len(s)/2:], url.QueryEscape(s),
			base64.StdEncoding.EncodeToString([]byte(s)),
			base64.RawURLEncoding.EncodeToString([]byte("pre"+s)),
			base64.StdEncoding.EncodeToString([]byte("p"+s+"post")),
		)
	}
	noise := []string{"a", "aa", "aaaa", "\n", " ", "xyz", "efgh", "abcd", "%", "="}
	var b strings.Builder
	for n := 20 + rng.IntN(60); n > 0; n-- {
		if rng.IntN(3) == 0 {
			p := pieces[rng.IntN(len(pieces))]
			b.WriteString(p)
		} else {
			b.WriteString(noise[rng.IntN(len(noise))])
		}
	}
	return b.String()
}

func randomChunks(rng *rand.Rand, in string) []string {
	var out []string
	for len(in) > 0 {
		n := 1 + rng.IntN(1+rng.IntN(40))
		n = min(n, len(in))
		out = append(out, in[:n])
		in = in[n:]
	}
	return out
}

func TestScrub_ResumeAtCutPointMatchesContinuous(t *testing.T) {
	secrets := []string{fake("one"), "abcdefgh-one-two", "efgh-one-two-xyz", "aaaaaaa", "p@ss word+/1"}
	base := mustNew(t, secrets...)
	rng := rand.New(rand.NewPCG(1, 2))
	for iter := 0; iter < 300; iter++ {
		input := randomInput(rng, secrets)
		oneShot := run(base.Fresh(), input)

		// Continuous run in random chunks, recording each settled cut.
		type cut struct{ settled, outLen int }
		var cuts []cut
		r := base.Fresh()
		var out []byte
		for _, c := range randomChunks(rng, input) {
			out = r.Feed(out, []byte(c))
			cuts = append(cuts, cut{int(r.Settled()), len(out)})
			if r.Settled() > r.Consumed() {
				t.Fatalf("settled %d beyond consumed %d", r.Settled(), r.Consumed())
			}
		}
		total := string(r.Flush(out))
		if total != oneShot {
			t.Fatalf("iter %d: chunking changed the output\n got  %q\n want %q", iter, total, oneShot)
		}
		if r.Settled() != int64(len(input)) {
			t.Fatalf("iter %d: after Flush settled %d, want %d", iter, r.Settled(), len(input))
		}

		for _, c := range cuts {
			// Everything before the cut is already final...
			if got := run(base.Fresh(), input[:c.settled]); got != total[:c.outLen] {
				t.Fatalf("iter %d: output before cut %d is not the redaction of input[:cut]\n got  %q\n want %q",
					iter, c.settled, total[:c.outLen], got)
			}
			// ...and a fresh redactor at the cut continues identically, in any chunking.
			rest := run(base.Fresh(), randomChunks(rng, input[c.settled:])...)
			if got := total[:c.outLen] + rest; got != total {
				t.Fatalf("iter %d: resume at %d diverged\n got  %q\n want %q", iter, c.settled, got, total)
			}
		}
	}
}

func TestScrub_HoldsBackOnlyPossiblePrefix(t *testing.T) {
	secret := fake("hold")
	r := mustNew(t, secret)
	out := r.Feed(nil, []byte("plain text, then "+secret[:4]))
	if string(out) != "plain text, then " || r.Settled() != int64(len(out)) {
		t.Fatalf("got %q settled %d", out, r.Settled())
	}
	// Not a match after all. A trailing byte may start a base64 form, so only
	// the flushed whole is checked.
	out = r.Feed(nil, []byte("zzz"))
	if out = r.Flush(out); string(out) != secret[:4]+"zzz" {
		t.Fatalf("got %q", out)
	}
}
