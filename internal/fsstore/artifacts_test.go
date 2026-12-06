package fsstore

import (
	"archive/zip"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/SaadoGit/ciproxy/internal/wire"
)

func put(t *testing.T, s *Store, attempt, rel, body string) {
	t.Helper()
	if _, err := s.PutArtifact(attempt, rel, strings.NewReader(body)); err != nil {
		t.Fatalf("PutArtifact(%s, %s): %v", attempt, rel, err)
	}
}

func paths(infos []ArtifactInfo) []string {
	var out []string
	for _, i := range infos {
		out = append(out, i.Path)
	}
	return out
}

func symlinkOrSkip(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlink creation not permitted on this Windows host: %v", err)
		}
		t.Fatal(err)
	}
}

func TestArtifacts_AttemptScoped_NoLeakAcrossRetry(t *testing.T) {
	s := openStore(t, t.TempDir(), Options{})
	put(t, s, "attempt-1", "out/report.txt", "partial upload from the lost attempt")
	put(t, s, "attempt-1", "stale.bin", "x")

	if got, err := s.ListArtifacts("attempt-2"); err != nil || len(got) != 0 {
		t.Fatalf("retry lists %v, %v; want nothing", got, err)
	}
	put(t, s, "attempt-2", "report.txt", "fresh")
	if got, _ := s.ListArtifacts("attempt-2"); fmt.Sprint(paths(got)) != "[report.txt]" {
		t.Fatalf("retry lists %v", paths(got))
	}
	if got, _ := s.ListArtifacts("attempt-1"); fmt.Sprint(paths(got)) != "[out/report.txt stale.bin]" {
		t.Fatalf("lost attempt lists %v", paths(got))
	}

	// The retry cannot name the old attempt's files, by path or by id.
	for _, rel := range []string{"../attempt-1/stale.bin", "out/report.txt", "/abs", "a/../../attempt-1/stale.bin"} {
		if f, err := s.OpenArtifact("attempt-2", rel); err == nil {
			f.Close()
			t.Errorf("OpenArtifact(attempt-2, %q) succeeded", rel)
		}
	}
	if _, err := s.OpenArtifact("../attempt-1", "stale.bin"); !errors.Is(err, ErrBadID) {
		t.Errorf("attempt id with a path: %v", err)
	}

	// Only the lost attempt's directory goes when it is removed.
	if err := s.RemoveArtifacts("attempt-1"); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.ListArtifacts("attempt-2"); len(got) != 1 {
		t.Fatalf("removing attempt-1 touched attempt-2: %v", paths(got))
	}
}

func TestArtifacts_PutConfinedAndCapped(t *testing.T) {
	s := openStore(t, t.TempDir(), Options{ArtifactMaxBytes: 100, ArtifactMaxFiles: 3})
	for _, rel := range []string{"../x", "/etc/x", "a/../../x", "a\\b", "C:/x", "", ".", "a//b", "a/", "./a"} {
		if _, err := s.PutArtifact(att, rel, strings.NewReader("x")); !errors.Is(err, ErrUnsafePath) {
			t.Errorf("PutArtifact(%q): err = %v, want ErrUnsafePath", rel, err)
		}
	}
	put(t, s, att, "a/b/c.txt", strings.Repeat("x", 60))
	// Over the cap: the partial file is gone and the earlier one intact.
	if _, err := s.PutArtifact(att, "big", strings.NewReader(strings.Repeat("y", 41))); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("over the byte cap: %v", err)
	}
	got, _ := s.ListArtifacts(att)
	if fmt.Sprint(paths(got)) != "[a/b/c.txt]" {
		t.Fatalf("after refused upload: %v", paths(got))
	}
	// Replacing a file counts only the new size.
	put(t, s, att, "a/b/c.txt", strings.Repeat("z", 100))
	put(t, s, att, "a/b/c.txt", "small")
	put(t, s, att, "two", "2")
	put(t, s, att, "three", "3")
	if _, err := s.PutArtifact(att, "four", strings.NewReader("4")); !errors.Is(err, ErrTooMany) {
		t.Fatalf("over the file cap: %v", err)
	}
}

func TestArtifacts_ListSkipsResultFileAndSymlinks(t *testing.T) {
	home := t.TempDir()
	s := openStore(t, home, Options{})
	put(t, s, att, wire.ResultFile, "{}")
	put(t, s, att, "sub/"+wire.ResultFile, "user file with the same name")
	put(t, s, att, "keep.txt", "k")
	outside := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(home, "artifacts", att)
	symlinkOrSkip(t, outside, filepath.Join(dir, "link-out"))
	symlinkOrSkip(t, "keep.txt", filepath.Join(dir, "link-in"))

	got, err := s.ListArtifacts(att)
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(paths(got)) != "[keep.txt sub/ciproxy-result.json]" {
		t.Fatalf("listed %v", paths(got))
	}
	// The hub itself still reads the result file.
	f, err := s.OpenArtifact(att, wire.ResultFile)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
}

func TestArtifacts_ReadRejectsSymlinkEscape(t *testing.T) {
	home := t.TempDir()
	s := openStore(t, home, Options{})
	put(t, s, att, "inner/ok.txt", "fine")
	outsideDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(outsideDir, "secret.txt"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(home, "artifacts", att)
	symlinkOrSkip(t, filepath.Join(outsideDir, "secret.txt"), filepath.Join(dir, "file-escape"))
	symlinkOrSkip(t, outsideDir, filepath.Join(dir, "dir-escape"))
	symlinkOrSkip(t, "../../..", filepath.Join(dir, "inner", "up"))
	symlinkOrSkip(t, "inner", filepath.Join(dir, "dir-inside"))
	symlinkOrSkip(t, "inner/ok.txt", filepath.Join(dir, "file-inside"))

	for _, rel := range []string{
		"file-escape", "dir-escape/secret.txt", "inner/up/secret.txt",
		"dir-inside/ok.txt", "file-inside", // a link that stays inside is not served either
	} {
		f, err := s.OpenArtifact(att, rel)
		if err == nil {
			b, _ := io.ReadAll(f)
			f.Close()
			t.Errorf("OpenArtifact(%q) succeeded, read %q", rel, b)
		}
	}
	// Writing through a link is refused too, and nothing lands outside.
	if _, err := s.PutArtifact(att, "dir-escape/new.txt", strings.NewReader("x")); err == nil {
		t.Error("PutArtifact through a symlinked directory succeeded")
	}
	if _, err := s.PutArtifact(att, "file-escape", strings.NewReader("overwritten")); err == nil {
		t.Error("PutArtifact over a symlink succeeded")
	}
	if b, _ := os.ReadFile(filepath.Join(outsideDir, "secret.txt")); string(b) != "secret" {
		t.Errorf("file outside the attempt directory changed: %q", b)
	}
	if _, err := os.Stat(filepath.Join(outsideDir, "new.txt")); err == nil {
		t.Error("file created outside the attempt directory")
	}
	// The plain file still reads.
	f, err := s.OpenArtifact(att, "inner/ok.txt")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(f)
	f.Close()
	if string(b) != "fine" {
		t.Fatalf("read %q", b)
	}
}

type zent struct {
	name string
	body string
	mode os.FileMode // 0: regular file
}

func buildZip(t *testing.T, ents ...zent) *zip.Reader {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range ents {
		h := &zip.FileHeader{Name: e.name, Method: zip.Deflate}
		if e.mode != 0 {
			h.SetMode(e.mode)
		}
		w, err := zw.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, e.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	zr, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	if err != nil {
		t.Fatal(err)
	}
	return zr
}

func TestExtract_RejectsZipSlipLinksAndBomb(t *testing.T) {
	home := t.TempDir()
	s := openStore(t, home, Options{ArtifactMaxBytes: 1 << 20, ArtifactMaxFiles: 2000})
	dir := filepath.Join(home, "artifacts", att)

	// A well-formed archive extracts, including its directory entries.
	st, err := s.ExtractZip(att, buildZip(t,
		zent{name: "docs/", mode: os.ModeDir | 0o755},
		zent{name: "docs/a.txt", body: "alpha"},
		zent{name: "b.txt", body: "beta"},
		zent{name: "back\\slash.txt", body: "converted to a separator"},
	))
	if err != nil || st.Files != 3 {
		t.Fatalf("good zip: %+v, %v", st, err)
	}
	if got, _ := s.ListArtifacts(att); fmt.Sprint(paths(got)) != "[b.txt back/slash.txt docs/a.txt]" {
		t.Fatalf("extracted %v", paths(got))
	}

	// Zip slip, absolute paths and links: refused, and nothing else of the
	// archive is written (the good first entry must not appear).
	bad := map[string]zent{
		"dotdot":         {name: "../evil.txt", body: "x"},
		"nested dotdot":  {name: "a/../../evil.txt", body: "x"},
		"backslash dots": {name: "..\\evil.txt", body: "x"},
		"absolute":       {name: "/evil.txt", body: "x"},
		"windows abs":    {name: "C:\\evil.txt", body: "x"},
		"backslash abs":  {name: "\\evil.txt", body: "x"},
		"symlink":        {name: "link", body: "/etc/passwd", mode: os.ModeSymlink | 0o777},
		"symlink dots":   {name: "link2", body: "../../..", mode: os.ModeSymlink | 0o777},
		"fifo":           {name: "pipe", mode: os.ModeNamedPipe | 0o600},
	}
	for name, e := range bad {
		fresh := "bad-" + strings.ReplaceAll(name, " ", "-")
		_, err := s.ExtractZip(fresh, buildZip(t, zent{name: "first.txt", body: "ok"}, e))
		if !errors.Is(err, ErrUnsafePath) {
			t.Errorf("%s: err = %v, want ErrUnsafePath", name, err)
		}
		if got, _ := s.ListArtifacts(fresh); len(got) != 0 {
			t.Errorf("%s: wrote %v before refusing", name, paths(got))
		}
	}
	// Nothing escaped the artifacts directory.
	for _, p := range []string{"evil.txt", filepath.Join("..", "evil.txt"), filepath.Join(dir, "..", "..", "evil.txt")} {
		if _, err := os.Stat(filepath.Join(home, p)); err == nil {
			t.Errorf("%s exists", p)
		}
	}

	// A bomb: tiny compressed, huge expanded. Refused up front by its header...
	huge := strings.Repeat("0", 3<<20)
	if _, err := s.ExtractZip("bomb-declared", buildZip(t, zent{name: "big", body: huge})); !errors.Is(err, ErrTooLarge) {
		t.Errorf("declared bomb: %v", err)
	}
	// ...and when the header lies, the extraction still stops: either our own
	// count of the bytes actually expanded (ErrTooLarge) or archive/zip's size
	// check (ErrFormat) ends it. The files already written by this call are removed.
	zr := buildZip(t, zent{name: "small", body: "s"}, zent{name: "big", body: huge})
	zr.File[1].UncompressedSize64 = 10
	if _, err := s.ExtractZip("bomb-lying", zr); !errors.Is(err, ErrTooLarge) && !errors.Is(err, zip.ErrFormat) {
		t.Errorf("lying bomb: %v", err)
	}
	if got, _ := s.ListArtifacts("bomb-lying"); len(got) != 0 {
		t.Errorf("lying bomb left %v", paths(got))
	}

	// File count cap.
	many := make([]zent, 2001)
	for i := range many {
		many[i] = zent{name: fmt.Sprintf("f%04d", i)}
	}
	if _, err := s.ExtractZip("many", buildZip(t, many...)); !errors.Is(err, ErrTooMany) {
		t.Errorf("2001 files: %v", err)
	}
	if got, _ := s.ListArtifacts("many"); len(got) != 0 {
		t.Errorf("file-cap refusal wrote %d files", len(got))
	}
	if st, err := s.ExtractZip("exactly", buildZip(t, many[:2000]...)); err != nil || st.Files != 2000 {
		t.Errorf("2000 files: %+v, %v", st, err)
	}

	// The cap is the attempt's total, not per call.
	s2 := openStore(t, t.TempDir(), Options{ArtifactMaxBytes: 10})
	put(t, s2, att, "existing", "123456")
	if _, err := s2.ExtractZip(att, buildZip(t, zent{name: "more", body: "12345"})); !errors.Is(err, ErrTooLarge) {
		t.Errorf("cap ignoring existing files: %v", err)
	}
}

func TestArtifacts_RemoveOneFileConfined(t *testing.T) {
	home := t.TempDir()
	s := openStore(t, home, Options{})
	put(t, s, att, "keep.txt", "keep")
	put(t, s, att, "out/drop.txt", "drop")
	if err := s.RemoveArtifact(att, "out/drop.txt"); err != nil {
		t.Fatalf("RemoveArtifact: %v", err)
	}
	if got, _ := s.ListArtifacts(att); fmt.Sprint(paths(got)) != "[keep.txt]" {
		t.Fatalf("after remove lists %v", paths(got))
	}
	if err := s.RemoveArtifact(att, "out/drop.txt"); err != nil {
		t.Fatalf("removing a missing file: %v", err)
	}
	if err := s.RemoveArtifact("never-uploaded", "x.txt"); err != nil {
		t.Fatalf("removing from a missing attempt dir: %v", err)
	}
	for _, rel := range []string{"../other/keep.txt", "/abs", "a/../../x"} {
		if err := s.RemoveArtifact(att, rel); !errors.Is(err, ErrUnsafePath) {
			t.Errorf("RemoveArtifact(%q) = %v, want ErrUnsafePath", rel, err)
		}
	}
	outside := filepath.Join(t.TempDir(), "victim.txt")
	if err := os.WriteFile(outside, []byte("v"), 0o600); err != nil {
		t.Fatal(err)
	}
	symlinkOrSkip(t, outside, filepath.Join(home, "artifacts", att, "link"))
	if err := s.RemoveArtifact(att, "link"); err == nil {
		t.Error("RemoveArtifact of a symlink succeeded")
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatalf("the link's target was touched: %v", err)
	}
}

// The directory variant, used by hosted adapters, applies the same rules.
func TestExtractZipDir_SameRules(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "artifacts")
	st, err := ExtractZipDir(dir, buildZip(t, zent{name: "out/report.txt", body: "ok"}, zent{name: "ciproxy-result.json", body: "{}"}), 10, 1<<20)
	if err != nil || st.Files != 2 {
		t.Fatalf("good zip: %+v, %v", st, err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "out", "report.txt")); err != nil || string(b) != "ok" {
		t.Fatalf("extracted file: %q, %v", b, err)
	}
	for name, zr := range map[string]*zip.Reader{
		"zip slip":  buildZip(t, zent{name: "../escape.txt", body: "x"}),
		"absolute":  buildZip(t, zent{name: "/abs.txt", body: "x"}),
		"symlink":   buildZip(t, zent{name: "link", body: "/etc/passwd", mode: os.ModeSymlink | 0o777}),
		"too large": buildZip(t, zent{name: "big.bin", body: strings.Repeat("a", 2048)}),
	} {
		if _, err := ExtractZipDir(dir, zr, 10, 1024); err == nil {
			t.Errorf("%s: extraction succeeded", name)
		}
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(dir), "escape.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("zip slip wrote outside the directory: %v", err)
	}
}

func TestExtractZipStream_SpoolsCapsAndReports(t *testing.T) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, _ := zw.Create("out/report.txt")
	io.WriteString(w, "ok")
	zw.Close()
	dir := filepath.Join(t.TempDir(), "a")
	files, err := ExtractZipStream(dir, bytes.NewReader(buf.Bytes()), 10, 1<<20)
	if err != nil || len(files) != 1 || files[0].Path != "out/report.txt" || files[0].Size != 2 {
		t.Fatalf("files = %+v, %v", files, err)
	}
	if _, err := ExtractZipStream(dir, bytes.NewReader(buf.Bytes()), 10, 10); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("over the cap: %v, want ErrTooLarge", err)
	}
	if _, err := ExtractZipStream(dir, strings.NewReader("not a zip"), 10, 1<<20); !errors.Is(err, ErrNotZip) {
		t.Fatalf("not a zip: %v, want ErrNotZip", err)
	}
}
