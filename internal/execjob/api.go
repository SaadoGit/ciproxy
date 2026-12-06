// Package execjob is the one executor (DESIGN §0 B2): a worker lease, a hosted
// stub running `ciproxy exec`, and local debugging all run a job through Run.
//
// Import direction: execjob imports manifest, wire, contain and scrub. contain
// never imports execjob. The CLI (`exec`, U2.2) and workerd (U2.3b) import
// execjob; neither is imported here.
//
// This file holds the contract: the types and the documentation of the
// functions. run.go (Run: steps and shells), env.go, artifacts.go, result.go
// (WriteResult) and plan.go (Plan, HostPlatform) hold the bodies.
package execjob

import (
	"errors"
	"io"
	"time"

	"github.com/SaadoGit/ciproxy/internal/contain"
	"github.com/SaadoGit/ciproxy/internal/manifest"
	"github.com/SaadoGit/ciproxy/internal/wire"
)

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
	// Fence, when closed, fences the job at once: its tree is killed with no
	// grace even while a graceful stop (a cancelled ctx, the job's timeout) is
	// still inside its grace period. Cancelling ctx with the cause ErrFenced
	// does the same when nothing else has cancelled it yet; Fence is for the
	// caller that must escalate after that. nil = never.
	Fence <-chan struct{}
	// CacheMounts are the bind mounts of the job's cache paths in container
	// mode (§5.3 step 6), allocated by workspace. Ignored for native jobs.
	CacheMounts []contain.Mount
	// NoDocker, when true, runs a container job whose container has
	// `fallback: native` natively instead of through Docker (the worker has no
	// usable Docker). A container without that fallback ignores it.
	NoDocker bool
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
