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
//
// Declared limits: a Unix process that calls setsid leaves the group (§6.1;
// container mode is the answer). In container mode, a create that dockerd
// finishes after the client was killed and later than the settle pause of
// the removal loop can leave a created container behind; the next worker
// start's Sweep removes it by the worker label, and nothing does when
// Cmd.Worker is empty.
package contain

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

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
	// reading of the same pid, and it is boot-scoped, so that an entry that
	// survived a reboot is never taken for ours: clock ticks since boot with
	// a hash of the boot ID in the high bits on Linux, process start time in
	// microseconds since the epoch on macOS (an entry earlier than
	// kern.boottime is from another boot), creation FILETIME on Windows.
	// 0 = unknown.
	LeaderStart int64 `json:"leader_start"`
	// Label is the container's `ciproxy.attempt=<lease>` selector, empty for a
	// native job.
	Label string `json:"label,omitempty"`
}

// Mount is one `-v Host:Target` of container mode (the cache paths of §5.3
// step 6): a bind mount, or a Docker named volume, which Docker creates on
// first use (R6-10).
type Mount struct {
	Host   string // absolute host directory, or a Docker volume name
	Target string // absolute path inside the container
}

// Container selects container mode for a Cmd. The command run is
// `docker run --rm --label ciproxy.worker=<W> --label ciproxy.attempt=<A>
// -v <Workspace>:/work -w /work [--user <uid>:<gid>] -e HOME=/tmp [-v <mount>…]
// -e NAME… <Image> sh -ec <Script>`
// (§7.1). Each name in EnvNames is passed as `-e NAME` and its value is read
// from Cmd.Env, so a value is in the docker client's environment and never in
// argv (I8).
type Container struct {
	Image     string
	Workspace string   // host directory mounted at /work
	Mounts    []Mount  // extra bind mounts
	EnvNames  []string // names (all present in Cmd.Env) the job sees inside the container
	Script    string   // the text given to `sh -ec`
	// User is the `--user` value (uid[:gid]). Empty means, off Windows, the
	// worker's own uid:gid, so files created in /work and in the mounted
	// caches belong to the worker rather than to root (R6-7).
	User string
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
	// Stderr, when set, receives stderr apart, on the same terms as Output,
	// and Output then receives stdout only (a caller that parses one stream
	// and reports the other, such as gitx).
	Stderr io.Writer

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
	cmd    *exec.Cmd
	sys    sysTree    // the group (Unix) or Job Object (Windows)
	docker *dockerCtl // nil for a native process

	exited  chan struct{} // closed by the reaper once the leader is reaped
	waitErr error         // cmd.Wait's error, readable after exited
	copied  chan struct{} // closed when every output copier ended; nil without Output and Stderr
	outR    []*os.File    // read ends of the output pipes

	mu         sync.Mutex
	gone       bool      // the leader is reaped and the tree is empty: never signal again
	fenced     bool      // Fence was called: no later Kill grants a grace
	graceUntil time.Time // Kill's grace: Wait does not SIGKILL the leftovers before it

	waitOnce sync.Once
	exit     Exit
	err      error
}

// Polling cadence of the "is the tree gone" checks, and how long Wait lets
// the output drain once the tree is empty (only a process that escaped the
// tree, e.g. with setsid, can still hold the pipe then; §6.1 declared limit).
const (
	pollEvery    = 10 * time.Millisecond
	drainTimeout = 5 * time.Second
)

// killGrace is KillGrace; tests shorten it.
var killGrace = KillGrace

// Start launches c already contained and returns once the process exists.
//
//   - Windows: CREATE_SUSPENDED | CREATE_NEW_PROCESS_GROUP, assign to a Job
//     Object with JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE, then resume the main
//     thread. If the assignment fails the process is terminated unresumed.
//   - Unix: Setpgid; Pdeathsig SIGKILL on Linux.
//   - Container: the docker client is started like a native process, labeled
//     as described on Container.
func Start(c Cmd) (*Proc, error) {
	p := &Proc{exited: make(chan struct{})}
	path, args := c.Path, c.Args
	entry := Entry{Lease: c.Attempt}
	if c.Container != nil {
		d, argv, err := dockerRun(c)
		if err != nil {
			return nil, err
		}
		p.docker, path, args = d, "docker", argv
		entry.Label = d.label
	}
	if len(args) == 0 {
		return nil, errors.New("contain: empty Args")
	}
	bin, err := lookPath(path, c.Env)
	if err != nil {
		return nil, err
	}
	if p.docker != nil {
		p.docker.bin = bin
	}
	env := c.Env
	if env == nil {
		env = []string{} // nil would inherit the worker's environment
	}
	cmd := &exec.Cmd{Path: bin, Args: args, Dir: c.Dir, Env: env}

	if c.Journal != nil {
		if err := c.Journal(entry); err != nil {
			return nil, fmt.Errorf("contain: journal: %w", err)
		}
	}
	var outW []*os.File // write ends, closed once the child holds its copies
	var sinks []io.Writer
	closeAll := func(fs []*os.File) {
		for _, f := range fs {
			f.Close()
		}
	}
	pipe := func(dst io.Writer) (*os.File, error) {
		r, w, err := os.Pipe()
		if err != nil {
			closeAll(p.outR)
			closeAll(outW)
			return nil, fmt.Errorf("contain: %w", err)
		}
		p.outR, outW, sinks = append(p.outR, r), append(outW, w), append(sinks, dst)
		return w, nil
	}
	if c.Output != nil {
		w, err := pipe(c.Output)
		if err != nil {
			return nil, err
		}
		cmd.Stdout, cmd.Stderr = w, w
	}
	if c.Stderr != nil {
		w, err := pipe(c.Stderr)
		if err != nil {
			return nil, err
		}
		cmd.Stderr = w
	}
	ready := func(pid int, leaderStart int64) error {
		if c.Journal == nil {
			return nil
		}
		entry.PGID, entry.LeaderStart = pid, leaderStart
		if err := c.Journal(entry); err != nil {
			return fmt.Errorf("contain: journal: %w", err)
		}
		return nil
	}
	p.sys, err = startContained(cmd, ready)
	closeAll(outW) // the child holds its own copies
	if err != nil {
		closeAll(p.outR)
		if p.docker != nil {
			err = errors.Join(err, p.docker.removeAll()) // the client may have created it
		}
		return nil, err
	}
	p.cmd = cmd
	if len(p.outR) > 0 {
		p.copied = make(chan struct{})
		var copiers sync.WaitGroup
		for i, r := range p.outR {
			copiers.Go(func() {
				if _, err := io.Copy(sinks[i], r); err != nil {
					io.Copy(io.Discard, r) // keep the pipe drained so the job never blocks
				}
			})
		}
		go func() {
			copiers.Wait()
			close(p.copied)
		}()
	}
	go func() {
		p.waitErr = cmd.Wait()
		close(p.exited)
	}()
	return p, nil
}

// Wait blocks until the leader has exited and the output has been fully
// copied, then kills whatever the leader left behind, so that nothing of the
// tree runs when it returns. It returns an error only when the wait itself
// failed, never for a non-zero exit.
func (p *Proc) Wait() (Exit, error) {
	p.waitOnce.Do(func() {
		<-p.exited
		for { // kill the leftovers until the tree is empty
			p.mu.Lock()
			done := p.refreshGone()
			if !done && !time.Now().Before(p.graceUntil) {
				p.sys.signal(true)
			}
			p.mu.Unlock()
			if done {
				break
			}
			time.Sleep(pollEvery)
		}
		if p.copied != nil {
			select {
			case <-p.copied:
			case <-time.After(drainTimeout):
				for _, r := range p.outR {
					r.Close()
				}
				<-p.copied
			}
			for _, r := range p.outR {
				r.Close()
			}
		}
		var errs []error
		if p.docker != nil {
			errs = append(errs, p.docker.removeAll())
		}
		var ee *exec.ExitError
		if p.waitErr != nil && !errors.As(p.waitErr, &ee) {
			errs = append(errs, fmt.Errorf("contain: wait: %w", p.waitErr))
		}
		if st := p.cmd.ProcessState; st != nil {
			p.exit = exitOf(st)
		}
		p.err = errors.Join(errs...)
		p.mu.Lock()
		p.sys.release()
		p.mu.Unlock()
	})
	return p.exit, p.err
}

// Kill stops the tree gracefully, for cancel and timeout: SIGTERM to the
// group, KillGrace, then SIGKILL (Windows: TerminateJobObject; Docker:
// `docker rm -f` by the attempt label, repeated until no container carries
// it, which also settles a cancel racing the container's creation).
// It returns when the tree is gone, so it can block for KillGrace. Run it
// beside Wait, not instead of it.
func (p *Proc) Kill() error {
	if p.docker != nil {
		return p.stopContainer()
	}
	p.mu.Lock()
	if !p.fenced {
		p.graceUntil = time.Now().Add(killGrace)
	}
	p.mu.Unlock()
	p.signal(false)
	if p.waitGone(killGrace) {
		return nil
	}
	p.signal(true)
	p.waitGone(0)
	return nil
}

// Fence stops the tree at once, with no grace: SIGKILL to the group,
// TerminateJobObject, `docker rm -f`. It is the lease self-fence of I6 and
// the answer to a stale session; it returns after the kill is issued, and
// Wait observes the death.
func (p *Proc) Fence() error {
	if p.docker != nil {
		return p.stopContainer()
	}
	p.mu.Lock()
	p.fenced, p.graceUntil = true, time.Time{} // a fence ends any grace, now and later
	p.mu.Unlock()
	p.signal(true)
	return nil
}

// stopContainer kills the docker client first, so it can send no further
// request (a create in flight is what races a cancel), then removes every
// container carrying the attempt label until none remains.
func (p *Proc) stopContainer() error {
	p.signal(true)
	p.waitGone(0)
	return p.docker.removeAll()
}

// signal sends the polite (force=false) or forced kill to the whole tree,
// unless the tree is gone: once the leader is reaped and the group empty,
// its number may belong to someone else.
func (p *Proc) signal(force bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.refreshGone() {
		p.sys.signal(force)
	}
}

// checkGone reports whether the leader is reaped and nothing of the tree is
// alive.
func (p *Proc) checkGone() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.refreshGone()
}

// refreshGone latches gone once the leader is reaped and nothing of the tree
// is alive. The caller holds mu.
func (p *Proc) refreshGone() bool {
	if !p.gone {
		select {
		case <-p.exited:
			p.gone = !p.sys.alive()
		default:
		}
	}
	return p.gone
}

// waitGone polls checkGone until it holds or limit passes (0 = no limit).
func (p *Proc) waitGone(limit time.Duration) bool {
	var deadline <-chan time.Time
	if limit > 0 {
		t := time.NewTimer(limit)
		defer t.Stop()
		deadline = t.C
	}
	tick := time.NewTicker(pollEvery)
	defer tick.Stop()
	for !p.checkGone() {
		select {
		case <-tick.C:
		case <-deadline:
			return false
		}
	}
	return true
}

// Sweep cleans up after a dead worker process; workerd calls it at start,
// before the first sync (§5.2 "Worker restart"). It
//
//   - removes every container labeled ciproxy.worker=<workerID>, whether or
//     not the journal knows it, and every container carrying a journaled
//     Label (a missing docker binary means none). Sweep runs docker with the
//     worker's own environment, so the worker must give it the same daemon
//     connection (DOCKER_HOST, DOCKER_CONTEXT) it gives its jobs;
//   - kills each journaled Unix process group only if its LeaderStart is from
//     the current boot and either no process currently has pid == PGID (a
//     group with no leader: within one boot the kernel does not reuse a
//     group's number while the group exists, so it is ours), or the process
//     that has it started at LeaderStart. Any other pid owner, an entry of
//     another boot or of unknown start, PGID 0 or 1, and the worker's own
//     group are left alone;
//   - does nothing for a native Windows entry: the Job Object died with the
//     worker's handle.
//
// A failure on one entry does not stop the sweep; the errors are joined.
func Sweep(entries []Entry, workerID string) error {
	var errs []error
	for _, e := range entries {
		errs = append(errs, sweepNative(e))
	}
	errs = append(errs, sweepContainers(entries, workerID))
	return errors.Join(errs...)
}

// lookPath resolves name on the PATH found in env (not the worker's own PATH:
// nothing is inherited). Relative PATH entries are ignored.
func lookPath(name string, env []string) (string, error) {
	if strings.ContainsRune(name, os.PathSeparator) || strings.ContainsRune(name, '/') {
		return name, nil
	}
	path := ""
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		if k == "PATH" || (runtime.GOOS == "windows" && strings.EqualFold(k, "PATH")) {
			path = v
		}
	}
	for _, dir := range filepath.SplitList(path) {
		if !filepath.IsAbs(dir) {
			continue
		}
		if p, err := exec.LookPath(filepath.Join(dir, name)); err == nil {
			return p, nil
		}
	}
	return "", fmt.Errorf("contain: %q not found on the PATH of Cmd.Env", name)
}

// DockerAvailable reports whether `docker` is on PATH and its daemon answers.
// workerd uses it for the Docker capability, and Docker tests use it to skip.
func DockerAvailable() bool {
	_, ok := DockerServerPlatform()
	return ok
}

// DockerServerPlatform is the platform the Docker daemon runs containers on,
// as "os/arch" in Go's vocabulary ("linux/amd64"), and whether the daemon
// answers. On Windows and macOS it is usually a Linux VM's, not the host's.
func DockerServerPlatform() (string, bool) {
	bin, err := exec.LookPath("docker")
	if err != nil {
		return "", false
	}
	out, err := dockerOut(bin, nil, "version", "--format", "{{.Server.Os}}/{{.Server.Arch}}")
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(out), true
}
