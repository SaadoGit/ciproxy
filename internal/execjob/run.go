package execjob

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/SaadoGit/ciproxy/internal/contain"
	"github.com/SaadoGit/ciproxy/internal/gitx"
	"github.com/SaadoGit/ciproxy/internal/manifest"
	"github.com/SaadoGit/ciproxy/internal/scrub"
	"github.com/SaadoGit/ciproxy/internal/wire"
)

// Run executes the job and always leaves ciproxy-result.json in Spec.OutDir
// for each of the four outcomes (WriteResult). Steps, in order:
//
//  1. Validate the Spec and create OutDir.
//  2. Observe the checkout's SHA (`git rev-parse HEAD` in Dir). When
//     ExpectedSHA is set and differs: write the result, return sha_mismatch.
//     A failure to read it is an error only when ExpectedSHA is set.
//  3. Run each Job.Run entry as one script, in order, stopping at the first
//     non-zero exit: native, a script file run by the job shell (bash
//     -euo pipefail, sh -e, pwsh -NoProfile -File; cmd /d /c; the default is
//     bash on Unix and pwsh on Windows) in a private temp directory outside
//     Dir; container (Job.Container non-nil): `sh -ec <script>` through
//     contain (§7.1). All through contain.Start.
//  4. Collect Job.Artifacts (doublestar globs relative to Dir) into OutDir:
//     regular files only, no symlink (neither a matched symlink nor a path
//     through a symlinked directory), no path outside Dir, never
//     ciproxy-result.json. Collected after passed, failed and timeout.
//  5. Write the result file, return.
//
// The returned error means the executor itself could not run (infrastructure:
// bad Spec, git or shell missing, docker failing to start, an unwritable
// OutDir, a containment failure). No outcome is claimed, no result file is
// written for it, and the caller treats it as infra_error (hosted: a missing
// file with a failed step is infra_error/setup, §3.2).
//
// Cancelling ctx stops the tree and returns an error wrapping
// context.Cause(ctx), with no result file: gracefully by default, at once when
// the cause is ErrFenced. Run returns only after the tree is gone (contain's
// Wait guarantee).
func Run(ctx context.Context, s Spec) (Result, error) {
	budget := s.Timeout
	if budget == 0 {
		budget = time.Duration(s.Job.Timeout)
	}
	switch {
	case s.Dir == "" || s.OutDir == "":
		return Result{}, errors.New("execjob: Dir and OutDir are required")
	case len(s.Job.Run) == 0:
		return Result{}, errors.New("execjob: the job has no run entry")
	case budget <= 0:
		return Result{}, errors.New("execjob: no timeout: set Spec.Timeout or Job.Timeout")
	}
	osName, arch := s.OS, s.Arch
	hostOS, hostArch := HostPlatform()
	osName, arch = first(osName, hostOS), first(arch, hostArch)
	var secrets []string
	for name, v := range s.Secrets {
		if len(v) < scrub.MinSecretLen {
			return Result{}, fmt.Errorf("execjob: secret %s is empty or shorter than %d bytes", name, scrub.MinSecretLen)
		}
		secrets = append(secrets, v)
	}
	dir, err := filepath.Abs(s.Dir)
	if err != nil {
		return Result{}, err
	}
	outDir, err := filepath.Abs(s.OutDir)
	if err != nil {
		return Result{}, err
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return Result{}, fmt.Errorf("execjob: %w", err)
	}

	res := Result{Wire: wire.Result{V: wire.ResultVersion, Attempt: s.Attempt, Job: s.Job.Name,
		ExpectedSHA: s.ExpectedSHA, StartedAt: time.Now().Unix()}}
	// A checkout that is not a git repository is fine unless a commit is expected.
	res.Wire.ObservedSHA, err = gitx.ResolveCommit(ctx, dir, "HEAD")
	if err != nil && s.ExpectedSHA != "" {
		return Result{}, cancelOr(ctx, fmt.Errorf("execjob: reading the checkout's commit: %w", err))
	}
	finish := func(o wire.Outcome, code int) (Result, error) {
		res.Wire.Outcome, res.Wire.ExitCode = o, code
		if o != wire.OutcomeSHAMismatch {
			var err error
			if res.Artifacts, err = collectArtifacts(dir, outDir, s.Job.Artifacts); err != nil {
				return Result{}, err
			}
		}
		res.Wire.FinishedAt = time.Now().Unix()
		if err := WriteResult(outDir, res.Wire); err != nil {
			return Result{}, err
		}
		return res, nil
	}
	if s.ExpectedSHA != "" && !strings.EqualFold(s.ExpectedSHA, res.Wire.ObservedSHA) {
		return finish(wire.OutcomeSHAMismatch, ExitSHAMismatch)
	}

	scripts, err := os.MkdirTemp("", "ciproxy-job-") // private (0700), outside the workspace
	if err != nil {
		return Result{}, fmt.Errorf("execjob: %w", err)
	}
	defer os.RemoveAll(scripts)
	logTo := s.Log
	if logTo == nil {
		logTo = io.Discard
	}
	log, err := scrub.NewWriter(logTo, secrets...)
	if err != nil {
		return Result{}, err
	}
	defer log.Close() // flushes the held-back tail, also when the job ends in an error

	x := &executor{s: s, dir: dir, osName: osName, scripts: scripts, log: log}
	inContainer := useContainer(s)
	if inContainer && s.Attempt == "" {
		// contain labels the container by attempt; a local run has none to give.
		var b [8]byte
		if _, err := rand.Read(b[:]); err != nil {
			return Result{}, err
		}
		x.attempt = "local-" + hex.EncodeToString(b[:])
	} else {
		x.attempt = s.Attempt
	}
	if x.env, x.envNames, err = buildEnv(s, inContainer); err != nil {
		return Result{}, err
	}
	if inContainer {
		timedOut, err := x.resolveImage(ctx, budget)
		if err != nil {
			return Result{}, cancelOr(ctx, err)
		}
		if timedOut {
			return finish(wire.OutcomeTimeout, ExitTimeout)
		}
	}
	for i, entry := range s.Job.Run {
		code, timedOut, err := x.step(ctx, i, entry, budget)
		if err != nil {
			return Result{}, err
		}
		switch {
		case timedOut:
			return finish(wire.OutcomeTimeout, ExitTimeout)
		case code != 0:
			return finish(wire.OutcomeFailed, code)
		}
	}
	if ctx.Err() != nil { // cancelled just as the last step ended
		return Result{}, cancelOr(ctx, nil)
	}
	return finish(wire.OutcomePassed, 0)
}

// useContainer reports whether the job's steps run through `docker run`: it
// has a container, unless that container allows `fallback: native` and the
// caller has no Docker.
func useContainer(s Spec) bool {
	k := s.Job.Container
	return k != nil && !(k.Fallback == manifest.ContainerFallbackNative && s.NoDocker)
}

// resolveImage is the image of the container: the manifest's own, or the one
// built from its Dockerfile (cached by content). The build runs inside the
// job's timeout budget, contained and journaled through contain.Start, and
// with the docker client's environment only: the job's variables and secrets
// never reach it.
func (x *executor) resolveImage(ctx context.Context, budget time.Duration) (timedOut bool, err error) {
	k := x.s.Job.Container
	if k.Dockerfile == "" {
		x.image = k.Image
		return false, nil
	}
	if x.deadline.IsZero() {
		x.deadline = time.Now().Add(budget)
	}
	bctx, cancel := context.WithDeadline(ctx, x.deadline)
	defer cancel()
	project := projectTag(x.s.Project)
	image, err := contain.EnsureImageWith(bctx, withoutNames(x.env, x.envNames), project, x.dir, k.Dockerfile, x.log,
		contain.ImageBuildHooks{Worker: x.s.WorkerID, Attempt: x.attempt, Journal: x.s.Journal, Fence: x.s.Fence})
	if err != nil {
		if ctx.Err() != nil {
			return false, cancelOr(ctx, err)
		}
		if errors.Is(bctx.Err(), context.DeadlineExceeded) {
			return true, nil
		}
		return false, fmt.Errorf("execjob: %w", err)
	}
	x.image = image
	return false, nil
}

// projectTag maps a manifest project name onto the [a-z0-9-]+ an image tag
// accepts; an empty or unusable name becomes "local".
func projectTag(name string) string {
	b := []byte(strings.ToLower(name))
	for i, c := range b {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
			b[i] = '-'
		}
	}
	if t := strings.Trim(string(b), "-"); t != "" {
		return t
	}
	return "local"
}

// first returns a when it is not the zero value, else b.
func first[T comparable](a, b T) T {
	var zero T
	if a != zero {
		return a
	}
	return b
}

// cancelOr is the error of a cancelled Run when ctx is done, else err.
func cancelOr(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return fmt.Errorf("execjob: stopped: %w", context.Cause(ctx))
	}
	return err
}

type executor struct {
	s        Spec
	dir      string
	osName   string
	scripts  string
	log      io.Writer
	attempt  string // the attempt contain labels and journals
	env      []string
	envNames []string // container mode: the variables the container receives
	image    string   // container mode: the image every step runs in

	deadline time.Time // zero until the first process has started
}

// step runs one run entry. It returns the exit code, or timedOut when the job's
// budget ran out (the entry was killed). An error means the executor failed or
// ctx was cancelled; the tree is gone in every case.
func (x *executor) step(ctx context.Context, i int, entry string, budget time.Duration) (code int, timedOut bool, err error) {
	if ctx.Err() != nil {
		return 0, false, cancelOr(ctx, nil)
	}
	cmd := contain.Cmd{Dir: x.dir, Env: x.env, Output: x.log, Worker: x.s.WorkerID, Attempt: x.attempt, Journal: x.s.Journal}
	if useContainer(x.s) {
		cmd.Container = &contain.Container{Image: x.image, Workspace: x.dir, Mounts: x.s.CacheMounts, EnvNames: x.envNames, Script: entry}
	} else if cmd.Path, cmd.Args, err = x.script(i, entry); err != nil {
		return 0, false, err
	}
	p, err := contain.Start(cmd)
	if err != nil {
		return 0, false, fmt.Errorf("execjob: %w", err)
	}
	if x.deadline.IsZero() {
		x.deadline = time.Now().Add(budget) // monotonic: the budget is for the whole job
	}
	type waited struct {
		exit contain.Exit
		err  error
	}
	done := make(chan waited, 1)
	go func() {
		e, err := p.Wait()
		done <- waited{e, err}
	}()
	timer := time.NewTimer(time.Until(x.deadline))
	defer timer.Stop()
	var w waited
	select {
	case w = <-done:
	case <-timer.C:
		timedOut = true
		err = x.stop(p, true)
		w = <-done
	case <-ctx.Done():
		err = x.stop(p, !errors.Is(context.Cause(ctx), ErrFenced))
		w = <-done
		return 0, false, cancelOr(ctx, errors.Join(err, w.err))
	}
	if err = errors.Join(err, w.err); err != nil {
		return 0, false, fmt.Errorf("execjob: %w", err)
	}
	return w.exit.Code, timedOut, nil
}

// stop ends p's tree: at once when it is not graceful (a fence), else with the
// grace of Kill, which closing Spec.Fence cuts short (a fence during a
// graceful stop must still kill the tree immediately, I6).
func (x *executor) stop(p *contain.Proc, graceful bool) error {
	if !graceful {
		return p.Fence()
	}
	killed := make(chan error, 1)
	go func() { killed <- p.Kill() }()
	select {
	case err := <-killed:
		return err
	case <-x.s.Fence:
		ferr := p.Fence() // a fence ends the grace: Kill's wait sees the tree gone
		return errors.Join(ferr, <-killed)
	}
}

// script writes entry to a private file and returns the command that runs it
// with the job shell (§7.1).
func (x *executor) script(i int, entry string) (path string, args []string, err error) {
	shell := x.s.Job.Shell
	if shell == "" {
		shell = manifest.ShellBash
		if x.osName == "windows" {
			shell = manifest.ShellPwsh
		}
	}
	ext := map[manifest.Shell]string{manifest.ShellBash: ".sh", manifest.ShellSh: ".sh", manifest.ShellPwsh: ".ps1", manifest.ShellCmd: ".cmd"}[shell]
	file := filepath.Join(x.scripts, fmt.Sprintf("step-%d%s", i+1, ext))
	if err := os.WriteFile(file, []byte(entry+"\n"), 0o700); err != nil {
		return "", nil, fmt.Errorf("execjob: %w", err)
	}
	switch shell {
	case manifest.ShellBash:
		return "bash", []string{"bash", "-euo", "pipefail", file}, nil
	case manifest.ShellSh:
		return "sh", []string{"sh", "-e", file}, nil
	case manifest.ShellPwsh:
		return "pwsh", []string{"pwsh", "-NoProfile", "-File", file}, nil
	case manifest.ShellCmd:
		return "cmd", []string{"cmd", "/d", "/c", file}, nil
	}
	return "", nil, fmt.Errorf("execjob: unknown shell %q", shell)
}
