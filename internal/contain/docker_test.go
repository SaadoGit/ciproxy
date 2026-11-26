package contain

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

const testImage = "alpine:latest"

// needDocker skips with the reason when no daemon or no local test image is
// there (a test never pulls).
func needDocker(t *testing.T) {
	t.Helper()
	if !DockerAvailable() {
		t.Skip("docker: no docker binary on PATH or its daemon does not answer")
	}
	if err := exec.Command("docker", "image", "inspect", testImage).Run(); err != nil {
		t.Skipf("docker: test image %s is not present locally (tests never pull)", testImage)
	}
}

func labeled(t *testing.T, label string) []string {
	t.Helper()
	out, err := exec.Command("docker", "ps", "-aq", "--filter", "label="+label).Output()
	if err != nil {
		t.Fatalf("docker ps: %v", err)
	}
	return strings.Fields(string(out))
}

func containerCmd(t *testing.T, attempt, script string) Cmd {
	return Cmd{
		Env:       append(os.Environ(), "JOB_SECRET=s3cr3t-value"),
		Container: &Container{Image: testImage, Workspace: t.TempDir(), EnvNames: []string{"JOB_SECRET"}, Script: script},
		Worker:    "w-" + attempt,
		Attempt:   attempt,
	}
}

func TestDockerRun_ArgvCarriesNamesNotValues(t *testing.T) {
	c := Cmd{
		Env:     []string{"PATH=/usr/bin", "JOB_SECRET=s3cr3t-value"},
		Worker:  "mac-1",
		Attempt: "a1",
		Container: &Container{Image: "alpine", Workspace: "/ws", Script: "make test",
			Mounts: []Mount{{Host: "/cache", Target: "/root/.cache"}}, EnvNames: []string{"JOB_SECRET"}},
	}
	d, argv, err := dockerRun(c)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"docker", "run", "--rm", "--label", "ciproxy.worker=mac-1", "--label", "ciproxy.attempt=a1",
		"-v", "/ws:/work", "-w", "/work"}
	if runtime.GOOS != "windows" {
		want = append(want, "--user", fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()))
	}
	want = append(want, "-e", "HOME=/tmp", "-v", "/cache:/root/.cache", "-e", "JOB_SECRET", "alpine", "sh", "-ec", "make test")
	if !slices.Equal(argv, want) {
		t.Fatalf("argv\n got %q\nwant %q", argv, want)
	}
	if strings.Contains(strings.Join(argv, " "), "s3cr3t") || slices.Contains(d.env, "JOB_SECRET=s3cr3t-value") {
		t.Fatal("a secret value reached argv or the cleanup env")
	}
	c.Container.EnvNames = []string{"MISSING"}
	if _, _, err := dockerRun(c); err == nil {
		t.Fatal("a container env name absent from Cmd.Env was accepted")
	}
}

func TestDockerRun_ExplicitUserWins(t *testing.T) {
	c := Cmd{Env: []string{"PATH=/usr/bin"}, Attempt: "a1",
		Container: &Container{Image: "alpine", Workspace: "/ws", Script: "true", User: "1234:5678"}}
	_, argv, err := dockerRun(c)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.Index(argv, "--user")
	if i < 0 || argv[i+1] != "1234:5678" || strings.Count(strings.Join(argv, " "), "--user") != 1 {
		t.Fatalf("argv %q: want exactly one --user 1234:5678", argv)
	}
	if !slices.Contains(argv, "HOME=/tmp") {
		t.Fatalf("argv %q lacks -e HOME=/tmp", argv)
	}
}

func TestContain_ContainerRunsAndExits(t *testing.T) {
	needDocker(t)
	var out strings.Builder
	c := containerCmd(t, fmt.Sprintf("run-%d", time.Now().UnixNano()), `test "$JOB_SECRET" = s3cr3t-value; pwd; exit 4`)
	c.Output = &out
	p := mustStart(t, c)
	ex, err := p.Wait()
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if ex.Code != 4 || strings.TrimSpace(out.String()) != "/work" {
		t.Fatalf("exit %+v, output %q; want 4 and /work", ex, out.String())
	}
	if ids := labeled(t, LabelAttempt+"="+c.Attempt); len(ids) != 0 {
		t.Fatalf("containers left after Wait: %v", ids)
	}
}

func TestContain_CancelRacingContainerCreate(t *testing.T) {
	needDocker(t)
	// Kill at several points of the client's life: before it sent the
	// create, while the create is in flight, and once the container runs.
	for _, delay := range []time.Duration{0, 20 * time.Millisecond, 80 * time.Millisecond, 250 * time.Millisecond, 1500 * time.Millisecond} {
		t.Run(delay.String(), func(t *testing.T) {
			attempt := fmt.Sprintf("race-%d", time.Now().UnixNano())
			label := LabelAttempt + "=" + attempt
			t.Cleanup(func() { _ = removeLabeled("docker", nil, label) })
			p := mustStart(t, containerCmd(t, attempt, "sleep 30"))
			time.Sleep(delay)
			if err := p.Kill(); err != nil {
				t.Fatalf("Kill: %v", err)
			}
			if _, err := p.Wait(); err != nil {
				t.Fatalf("Wait: %v", err)
			}
			// A late create would surface within this window.
			for range 10 {
				if ids := labeled(t, label); len(ids) != 0 {
					t.Fatalf("container %v carries %s after Kill", ids, label)
				}
				time.Sleep(50 * time.Millisecond)
			}
		})
	}
}

func TestSweep_SurvivingContainerRemoved(t *testing.T) {
	needDocker(t)
	worker := fmt.Sprintf("w-sweep-%d", time.Now().UnixNano())
	run := func(label string) {
		t.Helper()
		t.Cleanup(func() { _ = removeLabeled("docker", nil, label) })
		if out, err := exec.Command("docker", "run", "-d", "--label", label, testImage, "sleep", "60").CombinedOutput(); err != nil {
			t.Fatalf("docker run: %v: %s", err, out)
		}
	}
	journaled := LabelAttempt + "=" + worker + "-a1" // a `ciproxy exec` container: no worker label
	run(LabelWorker + "=" + worker)
	run(LabelWorker + "=" + worker + "-other")
	run(journaled)

	// A malformed label must not widen the filter to every attempt.
	entries := []Entry{{Lease: "a1", Label: journaled}, {Lease: "bad", Label: LabelAttempt + "="}}
	if err := Sweep(entries, worker); err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if ids := labeled(t, LabelWorker+"="+worker); len(ids) != 0 {
		t.Fatalf("worker container %v survived Sweep", ids)
	}
	if ids := labeled(t, journaled); len(ids) != 0 {
		t.Fatalf("journaled container %v survived Sweep", ids)
	}
	if ids := labeled(t, LabelWorker+"="+worker+"-other"); len(ids) != 1 {
		t.Fatalf("another worker's container was touched: %v", ids)
	}
}
