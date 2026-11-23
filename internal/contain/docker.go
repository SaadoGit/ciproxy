package contain

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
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
// empty twice, dockerSettle apart: a create the killed client had in flight
// lands inside that pause or not at all.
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

// sweepContainers removes every container of workerID. No docker binary
// means no container.
func sweepContainers(workerID string) error {
	if workerID == "" {
		return nil
	}
	bin, err := exec.LookPath("docker")
	if err != nil {
		return nil
	}
	return removeLabeled(bin, nil, LabelWorker+"="+workerID)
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
