package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"io"
	"testing"

	"github.com/SaadoGit/ciproxy/internal/stubs"
)

func TestArchive_OneExecutableAtTheRootAndNothingPersonal(t *testing.T) {
	for _, platform := range stubs.ReleasePlatforms() {
		name := stubs.BinaryName(platform)
		first, err := archive(name, []byte("binary of "+platform))
		if err != nil {
			t.Fatal(err)
		}
		again, err := archive(name, []byte("binary of "+platform))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(first, again) {
			t.Errorf("%s: two archives of the same input differ", platform)
		}

		gz, err := gzip.NewReader(bytes.NewReader(first))
		if err != nil {
			t.Fatal(err)
		}
		if !gz.ModTime.IsZero() || gz.Name != "" || gz.Comment != "" {
			t.Errorf("%s: gzip header holds a time, name or comment: %+v", platform, gz.Header)
		}
		tr := tar.NewReader(gz)
		h, err := tr.Next()
		if err != nil {
			t.Fatal(err)
		}
		if h.Name != name || h.Typeflag != tar.TypeReg || h.Mode != 0o755 {
			t.Errorf("%s: entry %q type %c mode %o, want %q regular 755", platform, h.Name, h.Typeflag, h.Mode, name)
		}
		if h.ModTime.Unix() != 0 || h.Uid != 0 || h.Gid != 0 || h.Uname != "" || h.Gname != "" {
			t.Errorf("%s: header holds a time or an owner: %+v", platform, h)
		}
		if body, _ := io.ReadAll(tr); string(body) != "binary of "+platform {
			t.Errorf("%s: body %q", platform, body)
		}
		if _, err := tr.Next(); err != io.EOF {
			t.Errorf("%s: more than one entry (%v)", platform, err)
		}
	}
}

func TestRun_RefusesAnythingButAReleaseTag(t *testing.T) {
	for _, v := range []string{"", "dev", "0.1.0", "v1", "v0.1.0;rm"} {
		if err := run(v, t.TempDir()); err == nil {
			t.Errorf("version %q accepted", v)
		}
	}
}
