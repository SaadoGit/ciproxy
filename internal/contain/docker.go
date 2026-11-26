package contain

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// Docker client timings: one docker CLI call, the pause before the final
// "still empty" listing, and the bound on the removal loop.
const (
	dockerCallTimeout = 30 * time.Second
	dockerSettle      = 200 * time.Millisecond
	dockerRemoveLimit = 2 * time.Minute
)

// dockerCtl removes the containers of one attempt.
type dockerCtl struct {
	bin   string   // resolved docker binary
	env   []string // the client env without the job's values
	label string   // "ciproxy.attempt=<A>"
}

// dockerRun builds the `docker run` argv of §7.1. Values of EnvNames stay in
// the client environment; argv carries only the names (I8).
func dockerRun(c Cmd) (*dockerCtl, []string, error) {
	k := c.Container
	if k.Image == "" || k.Workspace == "" || c.Attempt == "" {
		return nil, nil, errors.New("contain: container mode needs Image, Workspace and Attempt")
	}
	argv := []string{"docker", "run", "--rm"}
	if c.Worker != "" {
		argv = append(argv, "--label", LabelWorker+"="+c.Worker)
	}
	label := LabelAttempt + "=" + c.Attempt
	argv = append(argv, "--label", label, "-v", k.Workspace+":/work", "-w", "/work")
	// A container runs as root by default and would leave root-owned files in
	// /work and in the caches, which the worker's `git clean` and eviction
	// then cannot remove. HOME=/tmp is a fixed, non-secret, writable path for
	// the arbitrary uid (execjob refuses a job that sets HOME).
	if user := k.User; user != "" {
		argv = append(argv, "--user", user)
	} else if runtime.GOOS != "windows" {
		argv = append(argv, "--user", strconv.Itoa(os.Getuid())+":"+strconv.Itoa(os.Getgid()))
	}
	argv = append(argv, "-e", "HOME=/tmp")
	for _, m := range k.Mounts {
		argv = append(argv, "-v", m.Host+":"+m.Target)
	}
	job := map[string]bool{}
	for _, name := range k.EnvNames {
		if !hasEnv(c.Env, name) {
			return nil, nil, fmt.Errorf("contain: container env %q is not in Cmd.Env", name)
		}
		job[name] = true
		argv = append(argv, "-e", name)
	}
	argv = append(argv, k.Image, "sh", "-ec", k.Script)
	env := []string{} // never nil: nil would inherit the worker's environment
	for _, kv := range c.Env {
		if name, _, _ := strings.Cut(kv, "="); !job[name] {
			env = append(env, kv)
		}
	}
	return &dockerCtl{env: env, label: label}, argv, nil
}

func hasEnv(env []string, name string) bool {
	for _, kv := range env {
		if k, _, _ := strings.Cut(kv, "="); k == name {
			return true
		}
	}
	return false
}

// removeAll is `docker rm -f` by label, repeated until a listing comes back
// empty twice, dockerSettle apart, so a create the killed client had in
// flight is caught if dockerd finishes it within that pause. Declared limit:
// dockerd may finish a create later than that (it does not abandon a request
// whose client died). Such a container is created, never started; the next
// worker start's Sweep removes it by the worker label, and nothing does when
// Cmd.Worker is empty.
func (d *dockerCtl) removeAll() error {
	return removeLabeled(d.bin, d.env, d.label)
}

func removeLabeled(bin string, env []string, label string) error {
	deadline := time.Now().Add(dockerRemoveLimit)
	empty := 0
	for empty < 2 {
		if time.Now().After(deadline) {
			return fmt.Errorf("contain: containers labeled %s still present after %s", label, dockerRemoveLimit)
		}
		out, err := dockerOut(bin, env, "ps", "-aq", "--filter", "label="+label)
		if err != nil {
			return err
		}
		ids := strings.Fields(out)
		if len(ids) == 0 {
			if empty++; empty < 2 {
				time.Sleep(dockerSettle)
			}
			continue
		}
		empty = 0
		// An error here is a container --rm removed meanwhile; the next
		// listing decides.
		_, _ = dockerOut(bin, env, append([]string{"rm", "-f"}, ids...)...)
	}
	return nil
}

// sweepContainers removes every container of workerID and every container
// carrying a journaled attempt label. It runs docker with the worker's own
// environment: the worker must point it at the daemon its jobs use. No docker
// binary means no container.
func sweepContainers(entries []Entry, workerID string) error {
	var labels []string
	if workerID != "" {
		labels = append(labels, LabelWorker+"="+workerID)
	}
	journaled := 0
	for _, e := range entries {
		// Only a well-formed attempt selector: a corrupt one must not widen
		// the filter.
		if v, ok := strings.CutPrefix(e.Label, LabelAttempt+"="); ok && v != "" {
			labels = append(labels, e.Label)
			journaled++
		}
	}
	if len(labels) == 0 {
		return nil
	}
	bin, err := exec.LookPath("docker")
	if err != nil {
		return nil
	}
	// Every container this package starts is journaled with its attempt label
	// before `docker run`. With no such entry, a daemon that does not answer
	// can be running no container of ours, so there is nothing to sweep: a
	// worker on a host whose docker daemon is stopped still starts for native
	// jobs. With a journaled container the sweep keeps failing closed — a hung
	// daemon can still have that container running.
	if journaled == 0 {
		if _, err := dockerOut(bin, nil, "version", "--format", "{{.Server.Version}}"); err != nil {
			return nil
		}
	}
	var errs []error
	for _, l := range labels {
		errs = append(errs, removeLabeled(bin, nil, l))
	}
	return errors.Join(errs...)
}

// dockerOut runs one docker CLI call; env nil means the worker's own.
func dockerOut(bin string, env []string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), dockerCallTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = env
	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			err = fmt.Errorf("%w: %s", err, strings.TrimSpace(string(ee.Stderr)))
		}
		return "", fmt.Errorf("contain: docker %s: %w", args[0], err)
	}
	return string(out), nil
}
