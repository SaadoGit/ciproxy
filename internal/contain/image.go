package contain

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
)

// maxDockerfile bounds the Dockerfile read for hashing.
const maxDockerfile = 1 << 20

var projectNameRE = regexp.MustCompile(`^[a-z0-9-]+$`)

// imageLocks serialises builds per tag inside this process: parallel slots of
// one worker that need the same image build it once and the others reuse it.
// A lock is a one-slot channel so a waiter still honours its context.
var (
	imageLocksMu sync.Mutex
	imageLocks   = map[string]chan struct{}{}
)

func lockImage(ctx context.Context, tag string) (unlock func(), err error) {
	imageLocksMu.Lock()
	l, ok := imageLocks[tag]
	if !ok {
		l = make(chan struct{}, 1)
		imageLocks[tag] = l
	}
	imageLocksMu.Unlock()
	select {
	case l <- struct{}{}:
		return func() { <-l }, nil
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
}

// ImageBuildHooks connects `docker build` to a job's containment journal and
// lease fence (I6, §6.4).
type ImageBuildHooks struct {
	Worker  string
	Attempt string
	Journal func(Entry) error
	Fence   <-chan struct{}
}

// EnsureImage returns the tag `ciproxy-img/<project>:<sha256(Dockerfile)[:16]>`
// of the image built from dockerfileRel (a clean relative path inside
// workspaceDir), building it only when the local daemon does not have it. env
// is the docker client's environment (nil: the process's own); it must not
// carry job secrets. Build output is streamed to output when it is non-nil.
func EnsureImage(ctx context.Context, env []string, project, workspaceDir, dockerfileRel string, output io.Writer) (string, error) {
	return EnsureImageWith(ctx, env, project, workspaceDir, dockerfileRel, output, ImageBuildHooks{})
}

// EnsureImageWith is EnsureImage with containment hooks so `docker build` is
// process-group/Job-Object contained, journaled before execution, and killed
// cleanly on timeout, cancel or lease fence (I6, §6.4).
func EnsureImageWith(ctx context.Context, env []string, project, workspaceDir, dockerfileRel string, output io.Writer, hooks ImageBuildHooks) (string, error) {
	if !projectNameRE.MatchString(project) {
		return "", fmt.Errorf("contain: image project %q must match [a-z0-9-]+", project)
	}
	if err := checkRelPath(dockerfileRel); err != nil {
		return "", err
	}
	content, err := readDockerfile(workspaceDir, dockerfileRel)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(content)
	tag := fmt.Sprintf("ciproxy-img/%s:%s", project, hex.EncodeToString(sum[:])[:16])

	buildEnv := env
	var bin string
	if env == nil {
		buildEnv = os.Environ()
		bin, err = exec.LookPath("docker")
	} else {
		bin, err = lookPath("docker", env)
	}
	if err != nil {
		return "", fmt.Errorf("contain: image build: %w", err)
	}
	unlock, err := lockImage(ctx, tag)
	if err != nil {
		return "", fmt.Errorf("contain: image build: %w", err)
	}
	defer unlock()

	// Any inspect failure is a miss: a stopped daemon then fails the build
	// with its own message.
	inspect := exec.CommandContext(ctx, bin, "image", "inspect", tag)
	inspect.Env = buildEnv
	if inspect.Run() == nil {
		return tag, nil
	}
	if ctx.Err() != nil {
		return "", fmt.Errorf("contain: image inspect: %w", context.Cause(ctx))
	}

	abs, err := filepath.Abs(workspaceDir)
	if err != nil {
		return "", err
	}
	p, err := Start(Cmd{
		Path:    bin,
		Args:    []string{"docker", "build", "-t", tag, "-f", filepath.Join(abs, filepath.FromSlash(dockerfileRel)), abs},
		Dir:     abs,
		Env:     buildEnv,
		Output:  output,
		Worker:  hooks.Worker,
		Attempt: hooks.Attempt,
		Journal: hooks.Journal,
	})
	if err != nil {
		return "", fmt.Errorf("contain: docker build %s: %w", tag, err)
	}
	type waited struct {
		exit Exit
		err  error
	}
	done := make(chan waited, 1)
	go func() {
		e, err := p.Wait()
		done <- waited{e, err}
	}()
	var w waited
	select {
	case w = <-done:
	case <-hooks.Fence:
		_ = p.Fence()
		w = <-done
		return "", fmt.Errorf("contain: docker build %s: fenced", tag)
	case <-ctx.Done():
		killed := make(chan error, 1)
		go func() { killed <- p.Kill() }()
		select {
		case <-killed:
		case <-hooks.Fence:
			_ = p.Fence()
			<-killed
		}
		w = <-done
		return "", fmt.Errorf("contain: docker build %s: %w", tag, context.Cause(ctx))
	}
	if w.err != nil {
		return "", fmt.Errorf("contain: docker build %s: %w", tag, w.err)
	}
	if w.exit.Code != 0 {
		return "", fmt.Errorf("contain: docker build %s: exit status %d", tag, w.exit.Code)
	}
	return tag, nil
}

// checkRelPath refuses anything but a clean relative slash path inside its
// base.
func checkRelPath(rel string) error {
	if rel == "" || strings.HasPrefix(rel, "/") || strings.Contains(rel, `\`) || strings.ContainsRune(rel, 0) {
		return fmt.Errorf("contain: dockerfile path %q must be a relative slash path", rel)
	}
	for _, part := range strings.Split(rel, "/") {
		if part == ".." {
			return fmt.Errorf("contain: dockerfile path %q escapes the workspace", rel)
		}
	}
	return nil
}

// readDockerfile reads rel inside dir through os.Root, so no symlink on the
// way can lead out of dir, and refuses a Dockerfile that is itself a symlink
// or not a regular file.
func readDockerfile(dir, rel string) ([]byte, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("contain: dockerfile: %w", err)
	}
	defer root.Close()
	fi, err := root.Lstat(rel)
	if err != nil {
		return nil, fmt.Errorf("contain: dockerfile %q: %w", rel, err)
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("contain: dockerfile %q is not a regular file (mode %v)", rel, fi.Mode().Type())
	}
	f, err := root.Open(rel)
	if err != nil {
		return nil, fmt.Errorf("contain: dockerfile %q: %w", rel, err)
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxDockerfile+1))
	if err != nil {
		return nil, fmt.Errorf("contain: dockerfile %q: %w", rel, err)
	}
	if len(b) > maxDockerfile {
		return nil, fmt.Errorf("contain: dockerfile %q is larger than %d bytes", rel, maxDockerfile)
	}
	return b, nil
}
