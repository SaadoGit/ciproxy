// Package execjob is the one executor (DESIGN §0 B2): a worker lease, a hosted
// stub running `ciproxy exec`, and local debugging all run a job through Run.
//
// Import direction: execjob imports manifest, wire, contain and scrub. contain
// never imports execjob. The CLI (`exec`, U2.2) and workerd (U2.3b) import
// execjob; neither is imported here.
//
// This file holds the contract: types and signatures with stub bodies. U2.2
// replaces the bodies and adds run.go (steps and shells), env.go, artifacts.go,
// result.go and plan.go; the exported API does not change.
package execjob

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/ciproxy/ciproxy/internal/contain"
	"github.com/ciproxy/ciproxy/internal/manifest"
	"github.com/ciproxy/ciproxy/internal/wire"
)

var errNotImplemented = errors.New("execjob: not implemented")

// Exit codes the executor decides (the others are the job's own, or ciproxy's
// CLI codes of DESIGN §1).
const (
	// ExitSHAMismatch is what `ciproxy exec` exits with when the checkout is
	// not the expected commit, so a hosted step fails (§3.2). It is also the
	// exit_code written to the result file in that case.
	ExitSHAMismatch = 86
	// ExitTimeout is the exit_code recorded when the job was killed at its
	// timeout (the timeout(1) convention). A job's own exit 124 is an
	// ordinary failure; the outcome field tells them apart.
	ExitTimeout = 124
)

// ErrFenced is the cancellation cause (context.WithCancelCause) that makes Run
// stop the tree at once, with no grace: the lease self-fence of I6. Any other
// cancellation of the context is a graceful stop (SIGTERM, 10s, SIGKILL).
var ErrFenced = errors.New("execjob: lease fenced")

// BaseEnv is the fixed list of variable names copied from the executor's own
// environment into a native job's environment, when set. Nothing else of the
// runner's environment is inherited (§6.2): a secret present in a shared stub
// or in the worker's environment never reaches a job that did not declare it.
//
//	Unix:    PATH HOME USER LOGNAME LANG LC_ALL LC_CTYPE TZ TERM TMPDIR
//	Windows: PATH PATHEXT SystemRoot SystemDrive windir ComSpec USERNAME
//	         USERPROFILE HOMEDRIVE HOMEPATH APPDATA LOCALAPPDATA ProgramData
//	         ProgramFiles ProgramFiles(x86) ProgramW6432 TEMP TMP
//	         NUMBER_OF_PROCESSORS PROCESSOR_ARCHITECTURE
//
// (Names are matched case-insensitively on Windows.) The job's environment is,
// in increasing precedence: the base list, CI=true, Job.Env, Spec.Secrets.
//
// Container mode (Job.Container) is different: the job sees only CI=true,
// Job.Env and Spec.Secrets, never the host's PATH or HOME, which mean nothing
// in an image. The docker client itself gets the base list plus DOCKER_HOST,
// DOCKER_CONTEXT and DOCKER_CONFIG, and the container receives its variables
// with `-e NAME` (contain.Container.EnvNames).
var BaseEnv = []string{
	"PATH", "HOME", "USER", "LOGNAME", "LANG", "LC_ALL", "LC_CTYPE", "TZ", "TERM", "TMPDIR",
	"PATHEXT", "SystemRoot", "SystemDrive", "windir", "ComSpec", "USERNAME", "USERPROFILE",
	"HOMEDRIVE", "HOMEPATH", "APPDATA", "LOCALAPPDATA", "ProgramData", "ProgramFiles",
	"ProgramFiles(x86)", "ProgramW6432", "TEMP", "TMP", "NUMBER_OF_PROCESSORS", "PROCESSOR_ARCHITECTURE",
}

// Spec is everything Run needs. The worker builds it from a lease, the CLI
// from a manifest and its flags.
type Spec struct {
	// Job is the effective job (defaults merged), as in legs.job_json.
	Job manifest.Job
	// Project is the manifest project name. Informational: labels and logs.
	Project string
	// Attempt is the attempt (= lease) ID: the result file's `attempt`, the
	// container label and the journal key. Empty for local debugging.
	Attempt string
	// ExpectedSHA is the commit the checkout must be at (`--expect-sha`, the
	// lease's commit). Empty means unchecked (local debugging).
	ExpectedSHA string

	// Dir is the workspace: a checkout of the commit, the working directory of
	// every step, and the root of the artifacts globs.
	Dir string
	// OutDir receives ciproxy-result.json and the collected artifacts. Run
	// creates it if missing.
	OutDir string

	// OS and Arch name the platform in the manifest's vocabulary (linux,
	// macos, windows; amd64, arm64); see HostPlatform. They choose the default
	// shell and the script file kind. Empty means HostPlatform().
	OS, Arch string

	// Secrets are the job's resolved secrets, by name. They go into the job's
	// environment and into the scrubber; they never reach argv, disk or logs (I8).
	Secrets map[string]string
	// Timeout is the budget for the whole job (all steps together), enforced on
	// the monotonic clock from the first process start. Zero means
	// Job.Timeout; if that is zero too, Run fails with an error.
	Timeout time.Duration

	// Log receives the job's merged stdout and stderr, already scrubbed: Run
	// wraps it in scrub.Writer over the values of Secrets and flushes the
	// held-back tail before returning. nil discards.
	Log io.Writer

	// WorkerID labels containers `ciproxy.worker=<id>`. Empty (the CLI's
	// `exec`) labels none, so no worker's Sweep can remove them.
	WorkerID string
	// Journal is handed to contain for every process Run starts, so the
	// caller records it before the process can run user code (§6.4). Each step
	// is one process: the caller upserts the entry by Lease. nil = no journal.
	Journal func(contain.Entry) error
	// CacheMounts are the bind mounts of the job's cache paths in container
	// mode (§5.3 step 6), allocated by workspace. Ignored for native jobs.
	CacheMounts []contain.Mount
}

// Result is what Run observed.
type Result struct {
	// Wire is the typed result of §3.2, exactly what was written to the result
	// file and what the worker posts. Wire.Artifacts (the upload state) is left
	// unset: only the worker knows whether its uploads were accepted, and it
	// sets that field itself before posting.
	//
	// Outcome rules: all steps exit 0 → passed (ExitCode 0). A step exits
	// non-zero → failed with that code (128+signal if signalled), later steps
	// do not run. The budget ran out → timeout (ExitCode ExitTimeout).
	// ObservedSHA differs from a non-empty ExpectedSHA → sha_mismatch
	// (ExitCode ExitSHAMismatch), nothing is run. ExitCode is never 0 unless
	// the outcome is passed.
	Wire wire.Result
	// Artifacts lists the files collected into OutDir, by slash-separated path
	// relative to OutDir (which is their path relative to Dir), the same
	// shape the hub lists. The result file is never in the list.
	Artifacts []wire.Artifact
}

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
	return Result{}, errNotImplemented
}

// WriteResult writes r as dir/ciproxy-result.json (wire.ResultFile), atomically
// (temp file then rename), mode 0644. Run calls it for every outcome; it is
// exported for callers that must write a result themselves.
func WriteResult(dir string, r wire.Result) error {
	return errNotImplemented
}

// Plan computes the cache step of a hosted stub (`ciproxy exec --plan`, §7.2)
// for job on the given platform, reading hashed files from repoDir:
//
//	key         = ciproxy-<job>-<os>-<arch>-<hex sha256 of the rendered entry keys, each followed by "\n">
//	restoreKey  = ciproxy-<job>-<os>-<arch>-
//	paths       = the union of every entry's paths, as written, in first-seen order
//
// so a lockfile bump misses key but restores the previous cache through
// restoreKey. job is job.Name. Each entry key is a template with three forms:
// {{os}}, {{arch}} and {{hash "path"}} (the hex sha256 of that one file under
// repoDir; path is slash-separated, relative, and may not leave repoDir). An
// unknown template, or a hashed file that cannot be read, is an error. A job
// without cache entries yields empty strings and no error: the stub has no
// cache step.
func Plan(job manifest.Job, os, arch, repoDir string) (key, restoreKey string, paths []string, err error) {
	return "", "", nil, errNotImplemented
}

// HostPlatform returns the platform this process runs on, in the manifest's
// vocabulary (runtime.GOOS "darwin" is "macos").
func HostPlatform() (os, arch string) {
	return "", ""
}
