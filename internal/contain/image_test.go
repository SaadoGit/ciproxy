//go:build !windows

package contain

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// fakeDocker writes a `docker` shell script into a fresh directory and returns
// the directory. The script logs every call to <dir>/log and uses only shell
// builtins, so it works with a PATH made of that directory alone. body is the
// case statement of its subcommands ($1 $2 …).
func fakeDocker(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"" + filepath.Join(dir, "log") + "\"\n" + body + "\n"
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func fakeLog(t *testing.T, dir string) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "log"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

// buildsFakeDocker has `image inspect` succeed only after a `build`.
func buildsFakeDocker(t *testing.T) string {
	dir := fakeDocker(t, "")
	built := filepath.Join(dir, "built")
	body := `case "$1 $2" in
"image inspect") [ -e "` + built + `" ] ;;
build*) echo "Step 1/1 : FROM scratch"; : > "` + built + `" ;;
esac`
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte("#!/bin/sh\nprintf '%s\\n' \"$*\" >> \""+filepath.Join(dir, "log")+"\"\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func workspaceWithDockerfile(t *testing.T, rel, content string) string {
	t.Helper()
	ws := t.TempDir()
	p := filepath.Join(ws, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return ws
}

func TestEnsureImage_BuildsOnMissThenReusesOnHit(t *testing.T) {
	bin := buildsFakeDocker(t)
	env := []string{"PATH=" + bin}
	const df = "FROM alpine\nRUN echo hi\n"
	ws := workspaceWithDockerfile(t, "ci/Dockerfile", df)
	sum := sha256.Sum256([]byte(df))
	want := "ciproxy-img/example-app:" + hex.EncodeToString(sum[:])[:16]

	var out bytes.Buffer
	tag, err := EnsureImage(context.Background(), env, "example-app", ws, "ci/Dockerfile", &out)
	if err != nil || tag != want {
		t.Fatalf("EnsureImage = %q, %v; want %q", tag, err, want)
	}
	if !strings.Contains(out.String(), "Step 1/1") {
		t.Errorf("build output was not streamed: %q", out.String())
	}
	log := fakeLog(t, bin)
	if len(log) != 2 || log[0] != "image inspect "+want ||
		log[1] != "build -t "+want+" -f "+filepath.Join(ws, "ci", "Dockerfile")+" "+ws {
		t.Fatalf("docker calls on a miss: %q", log)
	}

	tag2, err := EnsureImage(context.Background(), env, "example-app", ws, "ci/Dockerfile", nil)
	if err != nil || tag2 != want {
		t.Fatalf("second EnsureImage = %q, %v", tag2, err)
	}
	if log = fakeLog(t, bin); len(log) != 3 || log[2] != "image inspect "+want {
		t.Fatalf("docker calls after a hit: %q (no build expected)", log)
	}

	// Changing the Dockerfile is a different image.
	if err := os.WriteFile(filepath.Join(ws, "ci", "Dockerfile"), []byte(df+"# v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if tag3, err := EnsureImage(context.Background(), env, "example-app", ws, "ci/Dockerfile", nil); err != nil || tag3 == want {
		t.Fatalf("changed Dockerfile gave %q, %v; want a new tag", tag3, err)
	}
}

func TestEnsureImage_UsesProcessPathWhenEnvNil(t *testing.T) {
	bin := buildsFakeDocker(t)
	t.Setenv("PATH", bin)
	ws := workspaceWithDockerfile(t, "Dockerfile", "FROM alpine\n")
	if _, err := EnsureImage(context.Background(), nil, "p", ws, "Dockerfile", nil); err != nil {
		t.Fatal(err)
	}
	if log := fakeLog(t, bin); len(log) != 2 {
		t.Fatalf("docker calls: %q", log)
	}
}

func TestEnsureImage_ConcurrentSameTagBuildsOnce(t *testing.T) {
	bin := buildsFakeDocker(t)
	env := []string{"PATH=" + bin}
	ws := workspaceWithDockerfile(t, "Dockerfile", "FROM alpine\n")
	var wg sync.WaitGroup
	tags := make([]string, 6)
	errs := make([]error, len(tags))
	for i := range tags {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tags[i], errs[i] = EnsureImage(context.Background(), env, "example-app", ws, "Dockerfile", nil)
		}()
	}
	wg.Wait()
	builds := 0
	for _, l := range fakeLog(t, bin) {
		if strings.HasPrefix(l, "build ") {
			builds++
		}
	}
	for i := range tags {
		if errs[i] != nil || tags[i] != tags[0] {
			t.Fatalf("caller %d: %q, %v", i, tags[i], errs[i])
		}
	}
	if builds != 1 {
		t.Fatalf("%d builds for one tag, want 1", builds)
	}
}

func TestEnsureImage_BuildFailureAndCancel(t *testing.T) {
	bin := fakeDocker(t, `case "$1" in image) exit 1;; build) echo "boom" >&2; exit 3;; esac`)
	env := []string{"PATH=" + bin}
	ws := workspaceWithDockerfile(t, "Dockerfile", "FROM alpine\n")
	var out bytes.Buffer
	if tag, err := EnsureImage(context.Background(), env, "p", ws, "Dockerfile", &out); err == nil || tag != "" ||
		!strings.Contains(err.Error(), "docker build") || !strings.Contains(out.String(), "boom") {
		t.Fatalf("failed build = %q, %v, output %q", tag, err, out.String())
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := EnsureImage(ctx, env, "p", ws, "Dockerfile", nil); err == nil {
		t.Fatal("a cancelled context built an image")
	}
	if _, err := EnsureImage(context.Background(), []string{"PATH=" + t.TempDir()}, "p", ws, "Dockerfile", nil); err == nil {
		t.Fatal("no docker binary: want an error")
	}
}

func TestEnsureImage_RejectsUnsafeInput(t *testing.T) {
	bin := buildsFakeDocker(t)
	env := []string{"PATH=" + bin}
	ws := workspaceWithDockerfile(t, "Dockerfile", "FROM alpine\n")
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "Dockerfile"), []byte("FROM evil\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.Symlink(filepath.Join(outside, "Dockerfile"), filepath.Join(ws, "escape.Dockerfile")))
	must(os.Symlink("Dockerfile", filepath.Join(ws, "inside.Dockerfile")))
	must(os.Symlink(outside, filepath.Join(ws, "linkdir")))
	must(os.Mkdir(filepath.Join(ws, "adir"), 0o755))

	cases := []struct{ name, project, rel string }{
		{"empty project", "", "Dockerfile"},
		{"uppercase project", "Example", "Dockerfile"},
		{"slash project", "a/b", "Dockerfile"},
		{"empty path", "p", ""},
		{"absolute path", "p", filepath.Join(outside, "Dockerfile")},
		{"dotdot", "p", "../Dockerfile"},
		{"embedded dotdot", "p", "adir/../../Dockerfile"},
		{"backslash", "p", `ci\Dockerfile`},
		{"symlink out of the workspace", "p", "escape.Dockerfile"},
		{"symlinked dockerfile inside", "p", "inside.Dockerfile"},
		{"path through a symlinked dir", "p", "linkdir/Dockerfile"},
		{"directory", "p", "adir"},
		{"missing", "p", "nope/Dockerfile"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if tag, err := EnsureImage(context.Background(), env, c.project, ws, c.rel, nil); err == nil {
				t.Fatalf("accepted: %q", tag)
			}
		})
	}
	if log := fakeLog(t, bin); len(log) != 0 {
		t.Fatalf("docker was called for a rejected input: %q", log)
	}
}

func TestDockerDiskUsage_ParsesUnits(t *testing.T) {
	bin := fakeDocker(t, `case "$1 $2" in
"system df") printf 'Images\t1.25GB\nContainers\t900MB\nLocal Volumes\t5GB\nBuild Cache\t512MiB (50%%)\n' ;;
esac`)
	t.Setenv("PATH", bin)
	got, err := DockerDiskUsage(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if want := int64(1.25e9) + 512<<20; got != want {
		t.Fatalf("DockerDiskUsage = %d, want %d", got, want)
	}
	if log := fakeLog(t, bin); len(log) != 1 || log[0] != `system df --format {{.Type}}\t{{.Size}}` {
		t.Fatalf("docker calls: %q", log)
	}
}

func TestParseDockerSize(t *testing.T) {
	for in, want := range map[string]int64{
		"0B": 0, "512B": 512, "1kB": 1000, "2KB": 2000, "1KiB": 1024, "1.5MB": 1_500_000, "3MiB": 3 << 20,
		"1.2GB (50%)": 1_200_000_000, "2GiB": 2 << 30, "1TB": 1e12, "1TiB": 1 << 40, "4.5 GB": 4_500_000_000,
	} {
		if got, err := parseDockerSize(in); err != nil || got != want {
			t.Errorf("parseDockerSize(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"", "GB", "12XB", "abc"} {
		if _, err := parseDockerSize(in); err == nil {
			t.Errorf("parseDockerSize(%q) accepted", in)
		}
	}
}

func TestDockerDiskUsage_Errors(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	if _, err := DockerDiskUsage(context.Background()); err == nil {
		t.Fatal("no docker binary: want an error")
	}
	t.Setenv("PATH", fakeDocker(t, `echo "daemon down" >&2; exit 1`))
	if _, err := DockerDiskUsage(context.Background()); err == nil || !strings.Contains(err.Error(), "daemon down") {
		t.Fatalf("failing docker: %v", err)
	}
	t.Setenv("PATH", fakeDocker(t, `printf 'Images\tlots\n'`))
	if _, err := DockerDiskUsage(context.Background()); err == nil {
		t.Fatal("an unparsable size was accepted")
	}
}

func TestDockerPrune(t *testing.T) {
	for _, tc := range []struct {
		aggressive bool
		want       []string
	}{
		{false, []string{"builder prune -f", "image prune -f"}},
		{true, []string{"builder prune -af", "image prune -af"}},
	} {
		bin := fakeDocker(t, "")
		t.Setenv("PATH", bin)
		if err := DockerPrune(context.Background(), tc.aggressive); err != nil {
			t.Fatal(err)
		}
		if log := fakeLog(t, bin); strings.Join(log, "|") != strings.Join(tc.want, "|") {
			t.Fatalf("aggressive=%v: docker calls %q, want %q", tc.aggressive, log, tc.want)
		}
	}
	// One failing prune does not stop the other, and is reported.
	bin := fakeDocker(t, `case "$1" in builder) echo nope >&2; exit 1;; esac`)
	t.Setenv("PATH", bin)
	if err := DockerPrune(context.Background(), false); err == nil || !strings.Contains(err.Error(), "nope") {
		t.Fatalf("failing builder prune: %v", err)
	}
	if log := fakeLog(t, bin); len(log) != 2 {
		t.Fatalf("image prune did not run after a builder prune failure: %q", log)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := DockerPrune(ctx, false); err == nil {
		t.Fatal("a cancelled context pruned")
	}
}
