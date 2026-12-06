package fsstore

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/SaadoGit/ciproxy/internal/scrub"
)

const att = "attempt-a"

func openStore(t *testing.T, home string, opt Options) *Store {
	t.Helper()
	s, err := Open(home, opt)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func newRedactor(t *testing.T, secrets ...string) *scrub.Redactor {
	t.Helper()
	r, err := scrub.New(secrets...)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// hub stands in for the hub and its store: it holds the two committed cursors
// the way the attempts row would, and commits them after a successful append.
type hub struct {
	t    *testing.T
	home string
	s    *Store
	red  *scrub.Redactor
	cur  LogCursors
	last ChunkResult
}

// post is the hub's handling of one POST: ApplyChunk, then the AcceptLog
// commit. It returns the acknowledged raw offset.
func (h *hub) post(at int64, chunk string, complete bool) (ack int64, accepted bool) {
	h.t.Helper()
	return h.postCommit(at, chunk, complete, true)
}

func (h *hub) postCommit(at int64, chunk string, complete, commit bool) (int64, bool) {
	h.t.Helper()
	res, err := h.s.ApplyChunk(att, h.cur, at, []byte(chunk), complete, h.red)
	if err != nil {
		h.t.Fatal(err)
	}
	if res.Accepted && commit {
		h.cur = LogCursors{RawOffset: res.NewRawOffset, PublicBytes: res.NewPublicBytes}
	}
	return res.NewRawOffset, res.Accepted
}

func (h *hub) file() string {
	h.t.Helper()
	b, err := os.ReadFile(filepath.Join(filepath.Join(h.home, "logs"), att+".log"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		h.t.Fatal(err)
	}
	return string(b)
}

func newHub(t *testing.T, secrets ...string) *hub {
	home := t.TempDir()
	return &hub{t: t, home: home, s: openStore(t, home, Options{}), red: newRedactor(t, secrets...)}
}

// deliver is a well-behaved worker: it posts its spool from the acknowledged
// offset, `piece` more bytes at a time (a held-back tail makes the next post
// longer, never shorter), then the final complete post.
func (h *hub) deliver(input string, piece int) {
	h.t.Helper()
	n := int64(len(input))
	ack, end := h.cur.RawOffset, int64(0)
	for ack < n {
		end = min(max(end, ack+int64(piece)), n)
		next, _ := h.post(ack, input[ack:end], false)
		switch {
		case next > ack:
			ack = next
		case end == n:
			// Only a held-back tail is left: the complete post flushes it.
			h.post(ack, input[ack:], true)
			return
		default:
			end += int64(piece)
		}
	}
	h.post(ack, input[ack:], true)
}

func oneShot(t *testing.T, input string, secrets ...string) string {
	t.Helper()
	r := newRedactor(t, secrets...)
	return string(r.Flush(r.Feed(nil, []byte(input))))
}

func TestLog_SecretSpanningPosts(t *testing.T) {
	secret := "s3cr3t-" + "value"
	input := "start\nkey=" + secret + " end\nkey=" + secret + "\n"
	for piece := 1; piece <= len(input); piece++ {
		h := newHub(t, secret)
		h.deliver(input, piece)
		if got, want := h.file(), oneShot(t, input, secret); got != want {
			t.Fatalf("piece %d: got %q, want %q", piece, got, want)
		}
		if strings.Contains(h.file(), "s3cr3t") {
			t.Fatalf("piece %d: secret leaked: %q", piece, h.file())
		}
		if h.cur.RawOffset != int64(len(input)) || h.cur.PublicBytes != int64(len(h.file())) {
			t.Fatalf("piece %d: cursors %+v for %d raw, %d public", piece, h.cur, len(input), len(h.file()))
		}
	}
}

func TestLog_DroppedAckReplaysWithoutDuplication(t *testing.T) {
	secret := "s3cr3t-" + "value"
	// The first post ends inside the secret, so the cursor stops short of it.
	input := "line one\nkey=" + secret + " done\n"
	cut := int64(strings.Index(input, secret) + 4)
	want := oneShot(t, input, secret)

	h := newHub(t, secret)
	ack, ok := h.post(0, input[:cut], false)
	if !ok || ack >= cut {
		t.Fatalf("first post: ack %d accepted %v, want a cursor short of %d", ack, ok, cut)
	}
	// The ack was lost: the worker re-posts the same chunk at the same offset.
	again, ok := h.post(0, input[:cut], false)
	if ok || again != ack {
		t.Fatalf("re-post: accepted %v ack %d, want a 409 with ack %d", ok, again, ack)
	}
	// It rewinds to the acknowledged offset and carries on.
	if _, ok := h.post(again, input[again:], true); !ok {
		t.Fatal("post at the acknowledged offset refused")
	}
	if got := h.file(); got != want {
		t.Fatalf("got %q, want the single-delivery result %q", got, want)
	}

	// A post ahead of the cursor is refused the same way.
	if ack, ok := h.post(h.cur.RawOffset+5, "x", false); ok || ack != h.cur.RawOffset {
		t.Fatalf("post ahead of the cursor: ack %d accepted %v", ack, ok)
	}
	if h.file() != want {
		t.Fatal("a refused post changed the file")
	}
}

func TestLog_CrashBetweenAppendAndCommit_TruncatesAndReplays(t *testing.T) {
	secret := "s3cr3t-" + "value"
	input := strings.Repeat("noise line\n", 5) + "key=" + secret + "\n" + strings.Repeat("more\n", 5)
	want := oneShot(t, input, secret)
	home := t.TempDir()

	h := &hub{t: t, home: home, s: openStore(t, home, Options{}), red: newRedactor(t, secret)}
	h.post(0, input[:20], false)
	committed := h.cur

	// The next chunk is appended and fsynced, but the hub dies before AcceptLog.
	h.postCommit(committed.RawOffset, input[committed.RawOffset:committed.RawOffset+25], false, false)
	if int64(len(h.file())) <= committed.PublicBytes {
		t.Fatal("test setup: the uncommitted append left no extra bytes")
	}
	h.s.Close()

	// Restart: reopen, truncate to the committed cursor, replay from the raw cursor.
	h2 := &hub{t: t, home: home, s: openStore(t, home, Options{}), red: newRedactor(t, secret), cur: committed}
	if err := h2.s.TruncateLog(att, committed.PublicBytes); err != nil {
		t.Fatal(err)
	}
	if got := int64(len(h2.file())); got != committed.PublicBytes {
		t.Fatalf("after truncate file is %d bytes, want %d", got, committed.PublicBytes)
	}
	h2.deliver(input, 17)
	if got := h2.file(); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}

	// A file shorter than its committed cursor is lost data, not replayable.
	if err := h2.s.TruncateLog(att, int64(len(want))+1); !errors.Is(err, ErrLogShort) {
		t.Fatalf("short file: err = %v, want ErrLogShort", err)
	}
	if err := h2.s.TruncateLog("never-written", 3); !errors.Is(err, ErrLogShort) {
		t.Fatalf("missing file: err = %v, want ErrLogShort", err)
	}
	if err := h2.s.TruncateLog("never-written", 0); err != nil {
		t.Fatalf("missing file at zero: %v", err)
	}
}

func TestLog_FailedCommitHealsOnNextPost(t *testing.T) {
	secret := "s3cr3t-" + "value"
	input := "aaaa\nbbbb\ncccc " + secret + "\n"
	h := newHub(t, secret)
	h.post(0, input[:5], false)
	h.postCommit(h.cur.RawOffset, input[5:10], false, false) // AcceptLog failed
	h.deliver(input, 7)
	if got, want := h.file(), oneShot(t, input, secret); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestLog_TailFlushedAtEnd(t *testing.T) {
	secret := "s3cr3t-" + "value"
	input := "build ok " + secret[:5] // ends on a possible secret prefix
	h := newHub(t, secret)

	ack, ok := h.post(0, input, false)
	if !ok || ack != int64(len("build ok ")) {
		t.Fatalf("ack %d accepted %v, want %d", ack, ok, len("build ok "))
	}
	if got := h.file(); got != "build ok " {
		t.Fatalf("tail published early: %q", got)
	}
	// The result POST flushes the tail.
	ack, ok = h.post(ack, input[ack:], true)
	if !ok || ack != int64(len(input)) {
		t.Fatalf("complete post: ack %d accepted %v, want %d", ack, ok, len(input))
	}
	if got := h.file(); got != input {
		t.Fatalf("got %q, want %q", got, input)
	}
	if h.cur.PublicBytes != int64(len(input)) {
		t.Fatalf("public bytes %d", h.cur.PublicBytes)
	}

	// A log with no output at all still gets a file when completed.
	h2 := newHub(t, secret)
	if _, ok := h2.post(0, "", true); !ok {
		t.Fatal("empty complete post refused")
	}
	if _, err := os.Stat(filepath.Join(filepath.Join(h2.home, "logs"), att+".log")); err != nil {
		t.Fatal(err)
	}
}

func TestLog_ReadLog(t *testing.T) {
	h := newHub(t)
	if b, err := h.s.ReadLog(att, 0, 10); err != nil || len(b) != 0 {
		t.Fatalf("missing log: %q, %v", b, err)
	}
	h.post(0, "0123456789", true)
	for _, c := range []struct {
		off, n int64
		want   string
	}{{0, 4, "0123"}, {8, 10, "89"}, {10, 5, ""}, {99, 5, ""}} {
		b, err := h.s.ReadLog(att, c.off, c.n)
		if err != nil || string(b) != c.want {
			t.Errorf("ReadLog(%d,%d) = %q, %v; want %q", c.off, c.n, b, err, c.want)
		}
	}
	if _, err := h.s.ReadLog("../evil", 0, 1); !errors.Is(err, ErrBadID) {
		t.Fatalf("path in attempt id: %v", err)
	}
}
