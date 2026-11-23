// Package gitx moves source between machines as git bundles and reads commits
// the hub and the workers need (DESIGN §4.5, §5.3). It shells out to git (>= 2.30).
// From internal/ it imports only contain, itself a leaf, to run the git
// commands that talk to a remote as a process tree it can kill whole.
package gitx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

// Sentinel errors a caller maps to wire answers (§5.1: 409 need_full, 422 wrong_commit).
var (
	// ErrNeedFull means the repository lacks the prerequisite commits of an incremental bundle.
	ErrNeedFull = errors.New("gitx: bundle prerequisites missing, a full bundle is needed")
	// ErrWrongCommit means the bundle does not carry exactly the expected commit.
	ErrWrongCommit = errors.New("gitx: bundle does not carry the expected commit")
)

var (
	shaRe   = regexp.MustCompile(`^[0-9a-f]{40}$`)
	runIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	verRe   = regexp.MustCompile(`git version (\d+)\.(\d+)`)

	versionOnce sync.Once
	versionErr  error
)

// checkVersion runs `git --version` once and requires >= 2.30.
func checkVersion() error {
	versionOnce.Do(func() {
		out, err := exec.CommandContext(context.Background(), "git", "--version").Output()
		if err != nil {
			versionErr = fmt.Errorf("gitx: git is not installed or not runnable: %w", err)
			return
		}
		m := verRe.FindStringSubmatch(string(out))
		if m == nil {
			versionErr = fmt.Errorf("gitx: cannot parse %q", strings.TrimSpace(string(out)))
			return
		}
		major, _ := strconv.Atoi(m[1])
		minor, _ := strconv.Atoi(m[2])
		if major < 2 || (major == 2 && minor < 30) {
			versionErr = fmt.Errorf("gitx: git %d.%d is too old, 2.30 or newer is required", major, minor)
		}
	})
	return versionErr
}

// hardenedEnv pins git's behaviour: no prompts, English messages and, unless
// userConfig, no system or global config. The hub's and workers' own
// repositories are hermetic; the user's working tree is read with the user's
// config (core.autocrlf, core.excludesFile, …) so a snapshot and IsDirty agree
// with what `git status` shows them.
func hardenedEnv(extra []string, userConfig bool) []string {
	env := append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	if !userConfig {
		env = append(env,
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_CONFIG_GLOBAL="+os.DevNull, // honoured by git >= 2.32, harmless before
		)
	}
	return append(env, extra...)
}

type runner struct {
	dir        string   // working directory
	env        []string // extra KEY=VALUE entries
	stdin      io.Reader
	userConfig bool // read the user's system and global git config (their working tree only)
}

// git runs `git <args>` and returns stdout. A failure carries git's stderr.
func (c runner) git(ctx context.Context, args ...string) ([]byte, error) {
	if err := checkVersion(); err != nil {
		return nil, err
	}
	full := append([]string{"-c", "core.hooksPath=" + os.DevNull, "-c", "gc.auto=0"}, args...)
	c2 := exec.CommandContext(ctx, "git", full...)
	c2.Dir = c.dir
	c2.Env = hardenedEnv(c.env, c.userConfig)
	c2.Stdin = c.stdin
	var stdout, stderr bytes.Buffer
	c2.Stdout, c2.Stderr = &stdout, &stderr
	if err := c2.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, &gitError{args: args, err: err, stderr: strings.TrimSpace(stderr.String())}
	}
	return stdout.Bytes(), nil
}

type gitError struct {
	args   []string
	err    error
	stderr string
}

func (e *gitError) Error() string {
	sub := "git"
	for i := 0; i < len(e.args); i++ {
		if e.args[i] == "-c" {
			i++
		} else if !strings.HasPrefix(e.args[i], "-") {
			sub = e.args[i]
			break
		}
	}
	return fmt.Sprintf("gitx: git %s: %v: %s", sub, e.err, e.stderr)
}

func (e *gitError) Unwrap() error { return e.err }

// stderrHas reports whether err is a git failure whose stderr contains s.
func stderrHas(err error, s string) bool {
	var ge *gitError
	return errors.As(err, &ge) && strings.Contains(ge.stderr, s)
}

func in(dir string) runner { return runner{dir: dir} }

// out runs git and returns trimmed stdout.
func (c runner) out(ctx context.Context, args ...string) (string, error) {
	b, err := c.git(ctx, args...)
	return strings.TrimSpace(string(b)), err
}

func checkSHA(sha string) error {
	if !shaRe.MatchString(sha) {
		return fmt.Errorf("gitx: %q is not a 40-hex commit id", sha)
	}
	return nil
}

func checkRunID(id string) error {
	if !runIDRe.MatchString(id) {
		return fmt.Errorf("gitx: invalid run id %q", id)
	}
	return nil
}

// ResolveCommit resolves a revision (branch, tag, HEAD, sha) to a full commit id.
func ResolveCommit(ctx context.Context, repoDir, rev string) (string, error) {
	if rev == "" || strings.HasPrefix(rev, "-") {
		return "", fmt.Errorf("gitx: invalid revision %q", rev)
	}
	return in(repoDir).out(ctx, "rev-parse", "--verify", rev+"^{commit}")
}

// IsDirty reports whether the working tree has tracked changes or untracked,
// non-ignored files: the files a dirty snapshot would carry.
func IsDirty(ctx context.Context, repoDir string) (bool, error) {
	out, err := runner{dir: repoDir, userConfig: true}.out(ctx, "--no-optional-locks", "status", "--porcelain=v1", "--untracked-files=normal")
	return out != "", err
}
