// Package contain starts a command already contained, and kills or sweeps its
// whole process tree (DESIGN §6.4: containment precedes execution). It is a
// leaf: it imports nothing from internal/ (stdlib and golang.org/x/sys only).
//
// This file holds the shared types and the exported signatures. U2.3a replaces
// the stub bodies and adds the platform files; the exported API below does not
// change:
//
//	contain_unix.go     //go:build unix     Setpgid (+ Pdeathsig on Linux), signal the group
//	contain_windows.go  //go:build windows  CREATE_SUSPENDED, Job Object, resume
//	start_linux.go, start_darwin.go         process start time of a pid (journal and Sweep)
//	docker.go                               docker run argv, label kill, label sweep
//
// What every platform guarantees:
//
//   - Start returns only with the process already inside its containment: a
//     descendant it spawns first thing is in the group or Job Object too.
//     If containment cannot be established the process is killed unresumed and
//     Start returns an error: fail closed.
//   - When Wait returns, nothing of the tree is running. Wait kills any
//     process the leader left behind, so a background process of one step can
//     never leak into the next job.
package contain

import (
	"errors"
	"io"
	"time"
)

var errNotImplemented = errors.New("contain: not implemented")

// KillGrace is how long Kill waits between the polite signal and the forced
// one on Unix (§6.4). Windows has no polite signal: Kill is TerminateJobObject.
const KillGrace = 10 * time.Second

// Labels put on every container (§6.4). The worker label is omitted when
// Cmd.Worker is empty.
const (
	LabelWorker  = "ciproxy.worker"
	LabelAttempt = "ciproxy.attempt"
)

// Entry is what the worker journals so that a later process can clean up
// after this one died (§6.4, §5.2 "Worker restart"). workerd persists the
// entries as work/leases.json; contain defines the content and never touches
// the file.
type Entry struct {
	Lease string `json:"lease"` // lease (= attempt) ID
	// PGID is the Unix process group of the leader (the leader's pid, since
	// the leader is started with Setpgid), or the leader's pid on Windows.
	// 0 for an entry whose process has not been created yet.
	PGID int `json:"pgid"`
	// LeaderStart identifies the leader beyond its pid so that a reused pid
	// is recognised. It is opaque and compared only for equality with a fresh
	// reading of the same pid: clock ticks since boot on Linux, process start
	// time in microseconds on macOS, creation FILETIME on Windows. 0 = unknown.
	LeaderStart int64 `json:"leader_start"`
	// Label is the container's `ciproxy.attempt=<lease>` selector, empty for a
	// native job.
	Label string `json:"label,omitempty"`
}

// Mount is one bind mount for container mode (the cache paths of §5.3 step 6).
type Mount struct {
	Host   string // absolute host directory
	Target string // absolute path inside the container
}

// Container selects container mode for a Cmd. The command run is
// `docker run --rm --label ciproxy.worker=<W> --label ciproxy.attempt=<A>
// -v <Workspace>:/work -w /work [-v <mount>…] -e NAME… <Image> sh -ec <Script>`
// (§7.1). Each name in EnvNames is passed as `-e NAME` and its value is read
// from Cmd.Env, so a value is in the docker client's environment and never in
// argv (I8).
type Container struct {
	Image     string
	Workspace string   // host directory mounted at /work
	Mounts    []Mount  // extra bind mounts
	EnvNames  []string // names (all present in Cmd.Env) the job sees inside the container
	Script    string   // the text given to `sh -ec`
}

// Cmd is a process to run contained.
type Cmd struct {
	// Native mode (Container == nil): Path is the executable, looked up on the
	// PATH of Env when it has no separator; Args is the full argv including
	// argv[0].
	Path string
	Args []string
	// Dir is the working directory of a native process. In container mode it
	// is the working directory of the docker client and is not the job's.
	Dir string
	// Env is the complete environment of the process. Nothing is inherited.
	// In container mode it is the docker client's environment (so it carries
	// whatever the client needs, such as PATH and DOCKER_HOST) plus the values
	// of Container.EnvNames; only the latter reach the job.
	Env []string
	// Container, when set, runs the job inside `docker run` instead of Path.
	Container *Container
	// Output receives the process's stdout and stderr merged, in order. Start
	// does not copy anything until the process exists; Wait returns after the
	// last byte was written. nil discards.
	Output io.Writer

	// Worker and Attempt label the container (§6.4). Worker empty (a
	// `ciproxy exec` outside a worker) means no worker label, so no Sweep can
	// ever remove that container.
	Worker  string
	Attempt string

	// Journal, when set, is called to record the process before it can do
	// anything (a func, not an interface: W6). It is called twice with the
	// same Lease, and the caller upserts by lease:
	//
	//  1. before launch: {Lease: Attempt, Label} with PGID and LeaderStart 0;
	//     the container label is known before docker runs;
	//  2. as soon as the process exists and before it runs user code (on
	//     Windows it is still suspended; on Unix it is the moment after
	//     fork, the only window that cannot be closed, narrowed on Linux by
	//     Pdeathsig): the same entry with PGID and LeaderStart filled.
	//
	// An error from either call aborts the start: the process is killed and
	// Start returns the error (fail closed).
	Journal func(Entry) error
}

// Exit is how a process ended.
type Exit struct {
	// Code is the exit code. When the leader was killed by a signal, Code is
	// 128+Signal (the shell convention), never 0.
	Code int
	// Signal is the Unix signal that killed the leader, 0 otherwise (always 0
	// on Windows, where Kill is TerminateJobObject with exit code 1).
	Signal int
}

// Proc is a started, contained process tree. All methods are safe to call
// from several goroutines and are idempotent.
type Proc struct {
	// Unexported fields are added by U2.3a: the leader, the group or Job
	// Object handle, the container label, the output copier.
}

// Start launches c already contained and returns once the process exists.
//
//   - Windows: CREATE_SUSPENDED | CREATE_NEW_PROCESS_GROUP, assign to a Job
//     Object with JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE, then resume the main
//     thread. If the assignment fails the process is terminated unresumed.
//   - Unix: Setpgid; Pdeathsig SIGKILL on Linux.
//   - Container: the docker client is started like a native process, labeled
//     as described on Container.
func Start(c Cmd) (*Proc, error) {
	return nil, errNotImplemented
}

// Wait blocks until the leader has exited and the output has been fully
// copied, then kills whatever the leader left behind, so that nothing of the
// tree runs when it returns. It returns an error only when the wait itself
// failed, never for a non-zero exit.
func (p *Proc) Wait() (Exit, error) {
	return Exit{}, errNotImplemented
}

// Kill stops the tree gracefully, for cancel and timeout: SIGTERM to the
// group, KillGrace, then SIGKILL (Windows: TerminateJobObject; Docker:
// `docker rm -f` by the attempt label, repeated until no container carries
// it, which also settles a cancel racing the container's creation).
// It returns when the tree is gone, so it can block for KillGrace. Run it
// beside Wait, not instead of it.
func (p *Proc) Kill() error {
	return errNotImplemented
}

// Fence stops the tree at once, with no grace: SIGKILL to the group,
// TerminateJobObject, `docker rm -f`. It is the lease self-fence of I6 and
// the answer to a stale session; it returns after the kill is issued, and
// Wait observes the death.
func (p *Proc) Fence() error {
	return errNotImplemented
}

// Sweep cleans up after a dead worker process; workerd calls it at start,
// before the first sync (§5.2 "Worker restart"). It
//
//   - removes every container labeled ciproxy.worker=<workerID>, whether or
//     not the journal knows it (a missing docker binary means none);
//   - kills each journaled Unix process group only if no process currently
//     has pid == PGID (a group with no leader: the kernel does not reuse a
//     group's number while the group exists, so it is ours), or the process
//     that has it started at LeaderStart. Any other pid owner is an unrelated
//     process and is left alone;
//   - does nothing for a native Windows entry: the Job Object died with the
//     worker's handle.
//
// A failure on one entry does not stop the sweep; the errors are joined.
func Sweep(entries []Entry, workerID string) error {
	return errNotImplemented
}

// DockerAvailable reports whether `docker` is on PATH and its daemon answers.
// workerd uses it for the Docker capability, and Docker tests use it to skip.
func DockerAvailable() bool {
	return false
}
