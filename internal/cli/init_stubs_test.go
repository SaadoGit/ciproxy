package cli

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/SaadoGit/ciproxy/internal/stubs"
)

const stubManifest = `version: 1
project: example-app
jobs:
  fast: {run: [./build.sh]}
  publish: {secrets: [NUGET_KEY], run: [./publish.sh]}
`

// stubRepo is a git repository holding a manifest, with the working directory in it.
func stubRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	git(t, dir, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, manifestFile), []byte(stubManifest), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	return dir
}

func TestInit_DoesNotOverwriteWithoutForce(t *testing.T) {
	dir := stubRepo(t)
	t.Setenv("NUGET_KEY", "planted-secret-value-123")
	gh, cm := filepath.Join(dir, ".github", "workflows", "ciproxy.yml"), filepath.Join(dir, "codemagic.yaml")
	var out, errOut strings.Builder
	if err := InitStubsFlags("github-actions,codemagic", "source@0123456789abcdef0123456789abcdef01234567", false, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{gh, cm} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("stub not written: %v", err)
		}
	}
	for _, want := range []string{"_ciproxy/**", "NUGET_KEY", "default branch"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String()+errOut.String(), "planted-secret-value") {
		t.Error("a secret value was printed")
	}

	// A user's own file is never replaced without --force, and nothing is written half-way.
	if err := os.WriteFile(gh, []byte("mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(cm); err != nil {
		t.Fatal(err)
	}
	err := InitStubsFlags("github-actions,codemagic", "source@0123456789abcdef0123456789abcdef01234567", false, &out, &errOut)
	if _, ok := err.(*usageError); !ok || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("second init: %v, want a usage error naming --force", err)
	}
	if got, _ := os.ReadFile(gh); string(got) != "mine\n" {
		t.Errorf("init overwrote the workflow: %q", got)
	}
	if _, err := os.Stat(cm); err == nil {
		t.Error("codemagic.yaml written although the run was refused")
	}
	if err := InitStubsFlags("github-actions,codemagic", "source@0123456789abcdef0123456789abcdef01234567", true, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(gh); string(got) == "mine\n" {
		t.Error("--force did not overwrite")
	}
	if _, err := os.Stat(cm); err != nil {
		t.Errorf("--force did not write codemagic.yaml: %v", err)
	}
}

func TestInit_StubFlagErrors(t *testing.T) {
	stubRepo(t)
	rev := "source@0123456789abcdef0123456789abcdef01234567"
	for name, c := range map[string][3]string{
		"no install":      {"github-actions", "", "--install"},
		"install only":    {"", "release", "--stub"},
		"unknown stub":    {"circleci", rev, "circleci"},
		"xcode cloud":     {"xcode-cloud", rev, "App Store Connect"},
		"bad install":     {"github-actions", "latest", "release or source@REV"},
		"unsafe revision": {"github-actions", "source@x;rm", "REV"},
	} {
		err := InitStubsFlags(c[0], c[1], false, &strings.Builder{}, &strings.Builder{})
		if _, ok := err.(*usageError); !ok || !strings.Contains(err.Error(), c[2]) {
			t.Errorf("%s: %v, want a usage error mentioning %q", name, err, c[2])
		}
	}
	// No manifest: nothing to generate from.
	dir := t.TempDir()
	git(t, dir, "init", "-q", "-b", "main")
	t.Chdir(dir)
	if err := InitStubsFlags("github-actions", rev, false, &strings.Builder{}, &strings.Builder{}); err == nil || !strings.Contains(err.Error(), "ciproxy init") {
		t.Errorf("no manifest: %v", err)
	}
}

// fakeSums is the SHA256SUMS of a release that was never built: each checksum
// is the SHA-256 of the archive's name, so it is fixed and no archive's.
func fakeSums(tag string, platforms ...string) string {
	var b strings.Builder
	for _, p := range platforms {
		name := stubs.ArchiveName(tag, p)
		fmt.Fprintf(&b, "%x  %s\n", sha256.Sum256([]byte(name)), name)
	}
	return b.String()
}

// releaseServer serves body for the SHA256SUMS of tag (404 for anything else)
// and points `init --install release` at it. hits counts the requests.
func releaseServer(t *testing.T, tag, body string) (hits *atomic.Int32) {
	t.Helper()
	hits = new(atomic.Int32)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path != "/"+tag+"/SHA256SUMS" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	old := releaseBase
	releaseBase = srv.URL + "/"
	t.Cleanup(func() { releaseBase = old })
	return hits
}

func TestInit_ReleaseEmbedsTheFetchedChecksums(t *testing.T) {
	dir := stubRepo(t)
	setVersion(t, "v0.1.0")
	hits := releaseServer(t, "v0.1.0", fakeSums("v0.1.0", stubs.ReleasePlatforms()...))
	// No --install: a stamped release installs itself.
	if err := InitStubsFlags("github-actions,codemagic", "", false, &strings.Builder{}, &strings.Builder{}); err != nil {
		t.Fatal(err)
	}
	if hits.Load() != 1 {
		t.Errorf("%d fetches, want 1 for both stubs", hits.Load())
	}
	for _, f := range []string{filepath.Join(".github", "workflows", "ciproxy.yml"), "codemagic.yaml"} {
		data, err := os.ReadFile(filepath.Join(dir, f))
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range stubs.ReleasePlatforms() {
			want := fmt.Sprintf("platform=%s; want=%x ;;", p, sha256.Sum256([]byte(stubs.ArchiveName("v0.1.0", p))))
			if !strings.Contains(string(data), want) {
				t.Errorf("%s lacks %q", f, want)
			}
		}
		if !strings.Contains(string(data), "/v0.1.0/ciproxy_0.1.0_${platform}.tar.gz") {
			t.Errorf("%s does not download the pinned release", f)
		}
	}
}

func TestInit_ReleaseNeedsAStampedBinaryAndAPublishedRelease(t *testing.T) {
	complete := fakeSums("v0.1.0", stubs.ReleasePlatforms()...)
	big := complete + strings.Repeat("# padding\n", sumsLimit/8)
	for name, c := range map[string]struct {
		version, body, want string
		usage               bool
	}{
		"dev build":        {"dev", complete, "development build", true},
		"missing platform": {"v0.1.0", fakeSums("v0.1.0", "linux_amd64", "linux_arm64", "darwin_amd64", "darwin_arm64"), "ciproxy_0.1.0_windows_amd64.tar.gz", false},
		"malformed":        {"v0.1.0", "not a checksum file\n", "line 1", false},
		"another release":  {"v0.1.0", fakeSums("v0.2.0", stubs.ReleasePlatforms()...), "no checksum", false},
		"too large":        {"v0.1.0", big, "larger than", false},
		"unpublished":      {"v0.3.0", complete, "HTTP 404", false},
	} {
		t.Run(name, func(t *testing.T) {
			dir := stubRepo(t)
			setVersion(t, c.version)
			hits := releaseServer(t, "v0.1.0", c.body)
			err := InitStubsFlags("github-actions", "release", false, &strings.Builder{}, &strings.Builder{})
			if _, isUsage := err.(*usageError); err == nil || isUsage != c.usage || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), "source@REV") {
				t.Fatalf("%v (usage error %v), want a refusal mentioning %q and source@REV", err, isUsage, c.want)
			}
			if _, err := os.Stat(filepath.Join(dir, ".github")); err == nil {
				t.Error("a stub was written although release mode was refused")
			}
			if c.version == "dev" && hits.Load() != 0 {
				t.Error("a dev build fetched a release")
			}
		})
	}

	t.Run("unreachable", func(t *testing.T) {
		stubRepo(t)
		setVersion(t, "v0.1.0")
		srv := httptest.NewServer(nil)
		old := releaseBase
		releaseBase = srv.URL + "/"
		t.Cleanup(func() { releaseBase = old })
		srv.Close()
		err := InitStubsFlags("github-actions", "release", false, &strings.Builder{}, &strings.Builder{})
		if err == nil || !strings.Contains(err.Error(), "source@REV") {
			t.Errorf("unreachable release host: %v", err)
		}
	})
}

func TestInit_DefaultInstallModeNeedsAStampedRelease(t *testing.T) {
	dir := stubRepo(t)
	hits := releaseServer(t, "v0.1.0", fakeSums("v0.1.0", stubs.ReleasePlatforms()...))
	for _, v := range []string{"dev", "abc1234", "v0.1"} {
		setVersion(t, v)
		err := InitStubsFlags("github-actions", "", false, &strings.Builder{}, &strings.Builder{})
		if _, ok := err.(*usageError); !ok || !strings.Contains(err.Error(), "--install source@REV") {
			t.Errorf("version %q without --install: %v, want a usage error naming source@REV", v, err)
		}
	}
	// An explicit source install never needs a release, stamped or not.
	setVersion(t, "v0.1.0")
	if err := InitStubsFlags("github-actions", "source@v0.1.0", false, &strings.Builder{}, &strings.Builder{}); err != nil {
		t.Fatal(err)
	}
	if hits.Load() != 0 {
		t.Errorf("%d fetches for dev builds and source installs, want 0", hits.Load())
	}
	data, err := os.ReadFile(filepath.Join(dir, ".github", "workflows", "ciproxy.yml"))
	if err != nil || !strings.Contains(string(data), "go install") {
		t.Errorf("source stub not written: %v", err)
	}
}
