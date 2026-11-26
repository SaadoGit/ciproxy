//go:build !windows

package execjob

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ciproxy/ciproxy/internal/contain"
	"github.com/ciproxy/ciproxy/internal/manifest"
	"github.com/ciproxy/ciproxy/internal/wire"
)

// fakeDockerOnPath puts a `docker` script first on PATH. It logs every call to
// <dir>/log, dumps its environment on `build` and `run` to <dir>/env.<verb>,
// reports an image as present once a `build` ran, and answers `ps` with
// nothing. The job's shell and tools stay reachable behind it on PATH.
func fakeDockerOnPath(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	script := `#!/bin/sh
printf '%s\n' "$*" >> "` + dir + `/log"
case "$1" in
image) [ -e "` + dir + `/built" ] ;;
build) env > "` + dir + `/env.build"; echo "built it"; : > "` + dir + `/built" ;;
run) env >> "` + dir + `/env.run" ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return dir
}

func dockerCalls(t *testing.T, dir string) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "log"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for l := range strings.SplitSeq(strings.TrimSpace(string(b)), "\n") {
		// ps/rm are contain's own cleanup calls.
		if f := strings.Fields(l); len(f) > 0 && f[0] != "ps" && f[0] != "rm" {
			out = append(out, l)
		}
	}
	return out
}

func TestRun_ContainerDockerfileBuildsOnceAndKeepsSecretsOutOfTheBuild(t *testing.T) {
	bin := fakeDockerOnPath(t)
	const secret = "s3cr3t-value-123"
	t.Setenv("CIPROXY_TEST_LEAK", "leak-value-xyz")
	s, log := newSpec(t, manifest.Job{
		Container: &manifest.Container{Dockerfile: "ci/Dockerfile"},
		Env:       map[string]string{"FROM_JOB": "job-val"},
		Run:       []string{"make one", "make two"},
	})
	s.Project = "Example_App"
	s.Secrets = map[string]string{"DECLARED_SECRET": secret}
	const df = "FROM alpine\n"
	if err := os.MkdirAll(filepath.Join(s.Dir, "ci"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.Dir, "ci", "Dockerfile"), []byte(df), 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(df))
	tag := "ciproxy-img/example-app:" + hex.EncodeToString(sum[:])[:16]

	res, err := Run(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	if res.Wire.Outcome != wire.OutcomePassed {
		t.Fatalf("outcome %s/%d\n%s", res.Wire.Outcome, res.Wire.ExitCode, log)
	}
	calls := dockerCalls(t, bin)
	var builds, runs int
	for _, c := range calls {
		switch {
		case strings.HasPrefix(c, "build "):
			builds++
		case strings.HasPrefix(c, "run "):
			runs++
			if !strings.Contains(c, " "+tag+" sh -ec ") || !strings.Contains(c, "-e HOME=/tmp") || !strings.Contains(c, "--user ") {
				t.Errorf("run call %q: want image %s, --user and HOME", c, tag)
			}
			if strings.Contains(c, secret) || strings.Contains(c, "job-val") {
				t.Errorf("a job value reached argv: %q", c)
			}
		}
	}
	if builds != 1 || runs != 2 {
		t.Fatalf("%d builds and %d runs, want 1 and 2:\n%s", builds, runs, strings.Join(calls, "\n"))
	}
	if !strings.Contains(log.String(), "built it") {
		t.Errorf("the build output is not in the job log:\n%s", log)
	}
	buildEnv, err := os.ReadFile(filepath.Join(bin, "env.build"))
	if err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{secret, "DECLARED_SECRET", "FROM_JOB", "job-val", "CIPROXY_TEST_LEAK", "CI=true"} {
		if strings.Contains(string(buildEnv), leak) {
			t.Errorf("docker build's environment contains %q", leak)
		}
	}
	runEnv, _ := os.ReadFile(filepath.Join(bin, "env.run"))
	if !strings.Contains(string(runEnv), "DECLARED_SECRET="+secret) {
		t.Errorf("the run client lost the secret it forwards by name:\n%s", runEnv)
	}

	// A second job with the same Dockerfile reuses the image.
	s.OutDir = filepath.Join(t.TempDir(), "out")
	if _, err := Run(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	builds = 0
	for _, c := range dockerCalls(t, bin) {
		if strings.HasPrefix(c, "build ") {
			builds++
		}
	}
	if builds != 1 {
		t.Fatalf("%d builds after a second job, want still 1", builds)
	}
}

func TestRun_ContainerImageUsedAsIs(t *testing.T) {
	bin := fakeDockerOnPath(t)
	s, _ := newSpec(t, manifest.Job{Container: &manifest.Container{Image: "alpine:3"}, Run: []string{"true"}})
	if res, err := Run(context.Background(), s); err != nil || res.Wire.Outcome != wire.OutcomePassed {
		t.Fatalf("Run = %+v, %v", res.Wire, err)
	}
	calls := dockerCalls(t, bin)
	if len(calls) != 1 || !strings.Contains(calls[0], " alpine:3 sh -ec true") {
		t.Fatalf("docker calls: %q (no build, no inspect expected)", calls)
	}
}

func TestRun_ContainerDockerfileFailureIsInfraError(t *testing.T) {
	bin := fakeDockerOnPath(t)
	s, _ := newSpec(t, manifest.Job{Container: &manifest.Container{Dockerfile: "Missing.Dockerfile"}, Run: []string{"true"}})
	if _, err := Run(context.Background(), s); err == nil {
		t.Fatal("a missing Dockerfile: want an error")
	}
	if _, err := os.Stat(filepath.Join(s.OutDir, wire.ResultFile)); err == nil {
		t.Fatal("an infrastructure error wrote a result file")
	}
	if calls := dockerCalls(t, bin); len(calls) != 0 {
		t.Fatalf("docker was called: %q", calls)
	}
}

func TestRun_FallbackNativeWithNoDockerRunsNatively(t *testing.T) {
	bin := dockerFailsOnPath(t)
	s, log := newSpec(t, manifest.Job{
		Container: &manifest.Container{Dockerfile: "Dockerfile", Fallback: manifest.ContainerFallbackNative},
		Env:       map[string]string{"FROM_JOB": "job-val"},
		Run:       []string{`echo "native ci=$CI job=$FROM_JOB"`},
	})
	s.NoDocker = true
	s.CacheMounts = nil
	res, err := Run(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	if res.Wire.Outcome != wire.OutcomePassed || !strings.Contains(log.String(), "native ci=true job=job-val") {
		t.Fatalf("outcome %s; log:\n%s", res.Wire.Outcome, log)
	}
	if _, err := os.Stat(filepath.Join(bin, "log")); err == nil {
		t.Fatal("docker was called for a native fallback")
	}
}

func TestRun_FallbackNativeWithDockerStillUsesContainer(t *testing.T) {
	bin := fakeDockerOnPath(t)
	s, _ := newSpec(t, manifest.Job{
		Container: &manifest.Container{Image: "alpine:3", Fallback: manifest.ContainerFallbackNative},
		Run:       []string{"true"},
	})
	if res, err := Run(context.Background(), s); err != nil || res.Wire.Outcome != wire.OutcomePassed {
		t.Fatalf("Run = %+v, %v", res.Wire, err)
	}
	if calls := dockerCalls(t, bin); len(calls) != 1 || !strings.HasPrefix(calls[0], "run ") {
		t.Fatalf("docker calls: %q", calls)
	}
}

func TestUseContainer(t *testing.T) {
	native := &manifest.Container{Image: "a", Fallback: manifest.ContainerFallbackNative}
	strict := &manifest.Container{Image: "a"}
	for _, tc := range []struct {
		name string
		s    Spec
		want bool
	}{
		{"no container", Spec{NoDocker: true}, false},
		{"strict container", Spec{Job: manifest.Job{Container: strict}}, true},
		{"strict container, NoDocker is ignored", Spec{Job: manifest.Job{Container: strict}, NoDocker: true}, true},
		{"native fallback with docker", Spec{Job: manifest.Job{Container: native}}, true},
		{"native fallback without docker", Spec{Job: manifest.Job{Container: native}, NoDocker: true}, false},
	} {
		if got := useContainer(tc.s); got != tc.want {
			t.Errorf("%s: useContainer = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestProjectTag(t *testing.T) {
	for in, want := range map[string]string{"example-app": "example-app", "Example_App": "example-app", "": "local", "___": "local", "a.b/c": "a-b-c"} {
		if got := projectTag(in); got != want {
			t.Errorf("projectTag(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRun_DockerfileBuildRespectsBudgetAndJournals(t *testing.T) {
	dir := t.TempDir()
	script := "#!/bin/sh\nif [ \"$1\" = \"image\" ] && [ \"$2\" = \"inspect\" ]; then exit 1; fi\nif [ \"$1\" = \"build\" ]; then sleep 5; exit 0; fi\nexit 0\n"
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	s, _ := newSpec(t, manifest.Job{
		Container: &manifest.Container{Dockerfile: "Dockerfile"},
		Run:       []string{"true"},
	})
	if err := os.WriteFile(filepath.Join(s.Dir, "Dockerfile"), []byte("FROM scratch\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s.Timeout = 250 * time.Millisecond
	journaled := 0
	s.Journal = func(e contain.Entry) error {
		if e.PGID != 0 {
			journaled++
		}
		return nil
	}
	res, err := Run(context.Background(), s)
	if err != nil {
		t.Fatalf("Run returned error instead of timeout outcome: %v", err)
	}
	if res.Wire.Outcome != wire.OutcomeTimeout || res.Wire.ExitCode != ExitTimeout {
		t.Fatalf("result = %+v, want timeout/%d", res.Wire, ExitTimeout)
	}
	if journaled == 0 {
		t.Fatal("docker build did not journal its process group before execution")
	}
}

// dockerFailsOnPath is a docker that records any call and fails it.
func dockerFailsOnPath(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"" + dir + "/log\"\nexit 99\n"
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return dir
}
