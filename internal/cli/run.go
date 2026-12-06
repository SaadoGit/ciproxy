package cli

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/SaadoGit/ciproxy/internal/gitx"
	"github.com/SaadoGit/ciproxy/internal/manifest"
	"github.com/SaadoGit/ciproxy/internal/wire"
)

const manifestFile = ".ciproxy.yaml"

type runOptions struct {
	target string
	detach bool
	attach string
	dirty  bool
	out    string
	json   bool
	flags  wire.RunFlags
	// title and description say what the run is for (R6-3): the flags, or
	// else CIPROXY_RUN_TITLE and CIPROXY_RUN_DESCRIPTION.
	title, description string
}

// Environment fallbacks of --title and --description, so an agent can set
// them once per session.
const (
	envRunTitle       = "CIPROXY_RUN_TITLE"
	envRunDescription = "CIPROXY_RUN_DESCRIPTION"
)

// Run is `ciproxy run <job|group>`: submit the current commit, stream the
// logs, fetch artifacts and exit with the result (DESIGN §1). The first
// interrupt cancels the run when this invocation submitted it without
// --detach; a second one ends the process.
func Run(args []string, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() { // the first signal is consumed: restore the default so a second one kills us
		<-ctx.Done()
		stop()
	}()
	return runWith(ctx, args, stdout, stderr)
}

func parseRun(args []string, stderr io.Writer) (o runOptions, code int, ok bool) {
	set := flag.NewFlagSet("run", flag.ContinueOnError)
	set.SetOutput(stderr)
	set.BoolVar(&o.detach, "detach", false, "submit and upload, then return without waiting")
	set.StringVar(&o.attach, "attach", "", "follow the existing run `RUN` instead of submitting; never cancels it")
	set.BoolVar(&o.flags.NoCache, "no-cache", false, "do not take a cached green")
	set.BoolVar(&o.flags.NoSupersede, "no-supersede", false, "do not supersede an earlier run of this branch")
	set.BoolVar(&o.dirty, "dirty", false, "submit a snapshot of the working tree")
	set.StringVar(&o.flags.Provider, "provider", "", "run only on provider `ID`")
	set.BoolVar(&o.flags.Report, "report", false, "report commit statuses for this run")
	set.BoolVar(&o.flags.SkipPreflight, "skip-preflight", false, "skip the secret preflight before a ref is published")
	set.StringVar(&o.out, "out", "", "download the artifacts of every job into `DIR`/<job>/")
	set.BoolVar(&o.json, "json", false, "logs to stderr, one final JSON object on stdout")
	set.StringVar(&o.title, "title", "", "what the run is for: one line, at most 120 bytes (default $"+envRunTitle+")")
	set.StringVar(&o.description, "description", "", "more about the run: at most 2000 bytes, newlines allowed (default $"+envRunDescription+")")
	pos, code, ok := parseFlags(set, args)
	if !ok {
		return o, code, false
	}
	given := map[string]bool{}
	set.Visit(func(f *flag.Flag) { given[f.Name] = true })
	var err error
	switch {
	case len(pos) > 1:
		err = usagef("want one job or group, got %d arguments", len(pos))
	case o.attach != "" && len(pos) == 1:
		err = usagef("--attach follows an existing run: give it no job or group")
	case o.attach == "" && len(pos) == 0:
		err = usagef("usage: ciproxy run <job|group> [flags]   or   ciproxy run --attach RUN")
	case o.attach != "" && !idRe.MatchString(o.attach):
		err = usagef("--attach: %q is not a run ID", o.attach)
	case o.attach != "" && o.detach:
		err = usagef("--attach and --detach cannot be combined")
	case o.detach && o.out != "":
		err = usagef("--out needs the run to finish: it cannot be combined with --detach")
	}
	if len(pos) == 1 {
		o.target = pos[0]
		if !nameRe.MatchString(o.target) {
			err = usagef("%q is not a job or group name", o.target)
		}
	}
	if o.attach != "" && err == nil {
		set.Visit(func(f *flag.Flag) {
			switch f.Name {
			case "dirty", "no-cache", "no-supersede", "provider", "report", "skip-preflight", "title", "description":
				err = usagef("--%s applies to a submission: it cannot be combined with --attach", f.Name)
			}
		})
	}
	if o.attach == "" && err == nil {
		// A flag beats the environment, even when given empty.
		if !given["title"] {
			o.title = os.Getenv(envRunTitle)
		}
		if !given["description"] {
			o.description = os.Getenv(envRunDescription)
		}
		if terr := wire.CheckRunTexts(o.title, o.description); terr != nil {
			err = usagef("--%v", terr)
		}
	}
	if err != nil {
		return o, fail(stderr, "run", err), false
	}
	return o, 0, true
}

// runWith is Run with the interrupt as a context, so tests can cancel it.
func runWith(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	o, code, ok := parseRun(args, stderr)
	if !ok {
		return code
	}
	s := &runSession{opts: o, stdout: stdout, stderr: stderr, logOut: stdout}
	if o.json {
		s.logOut = stderr
	}
	c, err := loadClient()
	if err != nil {
		return fail(stderr, "run", err)
	}
	s.c = c
	if o.attach != "" {
		s.runID = o.attach
		if s.last, err = c.run(ctx, o.attach, -1); err == nil {
			s.notef("attached to run %s (%s)", o.attach, s.last.State)
		}
	} else {
		err = s.submit(ctx)
	}
	if err == nil && o.detach {
		return s.detached()
	}
	if err == nil {
		err = s.follow(ctx)
	}
	return s.conclude(ctx, err)
}

type runSession struct {
	opts           runOptions
	stdout, stderr io.Writer
	logOut         io.Writer // where log lines go: stdout, or stderr with --json
	c              *hubClient
	runID          string
	submitted      bool     // this invocation created the run
	last           wire.Run // the last view of the run
}

func (s *runSession) notef(format string, a ...any) {
	fmt.Fprintf(s.stderr, "ciproxy: "+format+"\n", a...)
}

// ---- submit (§5.3 steps 1-2) -------------------------------------------------

func (s *runSession) submit(ctx context.Context) error {
	repo, err := gitOut(ctx, ".", "rev-parse", "--show-toplevel")
	if err != nil {
		return usagef("not inside a git repository")
	}
	repo = filepath.FromSlash(repo)
	if err := gitx.SweepTxRefs(ctx, repo, time.Now()); err != nil {
		s.notef("warning: could not sweep old transfer refs: %v", err)
	}
	commit, err := s.commit(ctx, repo)
	if err != nil {
		return err
	}
	m, err := readManifest(ctx, repo, commit)
	if err != nil {
		return err
	}
	if _, err := m.Expand(s.opts.target); err != nil { // a fast 64 before anything leaves the machine
		return usagef("%v", err)
	}
	branch, _ := gitOut(ctx, repo, "branch", "--show-current")
	subID, err := wire.NewID(time.Now(), rand.Reader)
	if err != nil {
		return err
	}
	resp, err := s.c.submit(ctx, wire.SubmitRequest{SubmissionID: subID, Project: m.Project, Commit: commit,
		Branch: branch, Target: s.opts.target, Flags: s.opts.flags, Title: s.opts.title, Description: s.opts.description})
	var he *hubError
	if errors.As(err, &he) && he.Status == http.StatusBadRequest && he.Code == wire.CodeInvalid &&
		(strings.HasPrefix(he.Message, "title:") || strings.HasPrefix(he.Message, "description:")) {
		// hub.require_title, or a hub with stricter limits: the caller's to fix (64).
		return usagef("--%s", he.Message)
	}
	if err != nil {
		return err
	}
	s.runID, s.submitted = resp.RunID, true
	s.notef("run %s submitted (%s, commit %s)", resp.RunID, resp.Source, short(commit))
	if resp.Source != wire.SourcePending {
		return nil
	}
	return s.upload(ctx, repo, commit, resp.Have)
}

// commit is HEAD, or with --dirty a snapshot of the working tree. A dirty tree
// without --dirty is refused: what would run is not what the user sees.
func (s *runSession) commit(ctx context.Context, repo string) (string, error) {
	dirty, err := gitx.IsDirty(ctx, repo)
	if err != nil {
		return "", err
	}
	switch {
	case dirty && !s.opts.dirty:
		return "", usagef("the working tree has uncommitted changes: commit them, or pass --dirty to run a snapshot of them")
	case dirty:
		return gitx.Snapshot(ctx, repo)
	}
	c, err := gitx.ResolveCommit(ctx, repo, "HEAD")
	if err != nil {
		return "", usagef("no commit to run: %v", err)
	}
	return c, nil
}

func readManifest(ctx context.Context, repo, commit string) (*manifest.Manifest, error) {
	data, err := gitx.Show(ctx, repo, commit, manifestFile)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, usagef("%s is not in the commit: run `ciproxy init` to create one", manifestFile)
	}
	if err != nil {
		return nil, err
	}
	m, err := manifest.Parse(data)
	if err != nil {
		return nil, usagef("%s: %v", manifestFile, err)
	}
	return m, nil
}

func gitOut(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

// upload bundles the commit against the tips both sides hold and PUTs it; on
// `409 need_full` it sends a full bundle once (§5.3 step 2).
func (s *runSession) upload(ctx context.Context, repo, commit string, have []string) error {
	b, err := gitx.CreateBundle(ctx, repo, commit, have, time.Now())
	if err != nil {
		return err
	}
	defer b.Close()
	err = s.c.putBundle(ctx, s.runID, b.Path)
	var he *hubError
	if errors.As(err, &he) && he.Code == wire.CodeNeedFull {
		s.notef("the hub lacks history this bundle leaves out: sending a full bundle")
		if err = b.Full(ctx); err == nil {
			err = s.c.putBundle(ctx, s.runID, b.Path)
		}
	}
	if errors.As(err, &he) && he.Code == wire.CodeStale {
		return errSuperseded
	}
	if err != nil {
		return err
	}
	if err := b.Confirm(ctx); err != nil { // the hub pinned the commit: the tx ref has done its job
		s.notef("warning: could not remove the transfer ref: %v", err)
	}
	return nil
}

// detached ends a --detach run: the run is submitted and its source uploaded.
func (s *runSession) detached() int {
	if s.opts.json {
		_ = writeJSON(s.stdout, runOutput{RunID: s.runID, State: string(wire.RunActive), Legs: []legOutput{}})
	} else {
		fmt.Fprintln(s.stdout, s.runID)
	}
	return exitOK
}

// ---- follow: run view and logs (§5.5) ------------------------------------------

// runView is the latest run view, shared with the log followers.
type runView struct {
	mu       sync.Mutex
	run      wire.Run
	done     bool          // the run is terminal: followers read what is left and stop
	finished chan struct{} // closed when done first becomes true
	changed  chan struct{} // closed and replaced on every update
}

func newRunView() *runView {
	return &runView{finished: make(chan struct{}), changed: make(chan struct{})}
}

func (v *runView) set(r wire.Run, done bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.run = r
	if done && !v.done {
		close(v.finished)
	}
	v.done = v.done || done
	close(v.changed)
	v.changed = make(chan struct{})
}

func (v *runView) get() (r wire.Run, done bool, changed <-chan struct{}) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.run, v.done, v.changed
}

func terminalLeg(st wire.LegState) bool {
	switch st {
	case wire.LegPassed, wire.LegFailed, wire.LegErrored, wire.LegCanceled, wire.LegSkipped:
		return true
	}
	return false
}

// follow long-polls the run until it is terminal while one follower per leg
// streams that leg's log. It leaves the final view in s.last.
func (s *runSession) follow(ctx context.Context) error {
	fctx, stopFollowers := context.WithCancel(ctx)
	defer stopFollowers()
	var (
		view     = newRunView()
		wg       sync.WaitGroup
		logMu    sync.Mutex
		started  = map[string]bool{}
		version  = int64(-1)
		prefixed bool
	)
	for {
		run, err := s.c.run(ctx, s.runID, version)
		if err != nil {
			stopFollowers()
			wg.Wait()
			return err
		}
		s.last, version = run, run.Version
		done := run.State != wire.RunActive
		view.set(run, done)
		if len(run.Legs) > 1 {
			prefixed = true // legs appear together, before the first log line of any
		}
		for _, l := range run.Legs {
			if started[l.Job] || (len(l.Attempts) == 0 && l.ResultAttemptID == "") {
				continue // nothing to read yet
			}
			started[l.Job] = true
			sink := &logSink{mu: &logMu, w: s.logOut, atStart: true}
			if prefixed {
				sink.prefix = "[" + l.Job + "] "
			}
			wg.Add(1)
			go func(job string) {
				defer wg.Done()
				s.followLeg(fctx, view, job, sink)
			}(l.Job)
		}
		if done {
			break
		}
	}
	wg.Wait()
	return ctx.Err()
}

// followLeg writes a leg's log as it grows. It reads by offset; when the leg
// is retried it prints a separator and continues with the new attempt from 0.
// Once the run is terminal it reads what is committed and stops.
func (s *runSession) followLeg(ctx context.Context, v *runView, job string, sink *logSink) {
	defer sink.flush()
	var cur string
	var off int64
	for {
		run, draining, changed := v.get()
		rctx, cancel := context.WithCancel(ctx)
		if !draining {
			go func() { // the run ends: a held read must not outlive it
				select {
				case <-v.finished:
					cancel()
				case <-rctx.Done():
				}
			}()
		}
		chunk, err := s.c.log(rctx, s.runID, job, cur, off, !draining)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if _, nowDraining, _ := v.get(); !draining && nowDraining && errors.Is(err, context.Canceled) {
				continue // cut short because the run ended: read what is committed
			}
			s.notef("warning: the log of %s is unavailable: %v", job, err)
			return
		}
		sink.write(chunk.Data)
		if cur == "" {
			cur = chunk.Attempt
		}
		off = chunk.Next
		switch {
		case chunk.Complete && chunk.Latest != "" && chunk.Latest != cur:
			sink.note(retryNote(run, job, chunk.Latest))
			cur, off = chunk.Latest, 0
		case chunk.Complete:
			// All of the latest attempt is here. More comes only if the leg is retried.
			if l, _ := legOf(run, job); draining || terminalLeg(l.State) {
				return
			}
			select {
			case <-changed:
			case <-ctx.Done():
				return
			}
		case len(chunk.Data) == 0 && draining:
			return
		}
	}
}

func retryNote(r wire.Run, job, attempt string) string {
	if l, ok := legOf(r, job); ok {
		for _, a := range l.Attempts {
			if a.ID == attempt {
				return fmt.Sprintf("--- retry: attempt %d on %s ---", a.Seq, a.Provider)
			}
		}
	}
	return "--- retry: next attempt ---"
}

// logSink writes one leg's log lines to the shared output. In a group each
// line carries the "[job] " prefix, so lines are cut at newlines; a lone job
// passes through unchanged.
type logSink struct {
	mu      *sync.Mutex // shared by the sinks of one run, so lines never interleave
	w       io.Writer
	prefix  string
	part    []byte // the unfinished last line, prefixed mode only
	atStart bool   // the last byte written was a newline
}

func (l *logSink) write(p []byte) {
	if len(p) == 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.prefix == "" {
		_, _ = l.w.Write(p)
		l.atStart = p[len(p)-1] == '\n'
		return
	}
	l.part = append(l.part, p...)
	for {
		i := bytes.IndexByte(l.part, '\n')
		if i < 0 {
			return
		}
		l.emit(l.part[:i+1])
		l.part = l.part[i+1:]
	}
}

func (l *logSink) emit(line []byte) {
	_, _ = io.WriteString(l.w, l.prefix)
	_, _ = l.w.Write(line)
}

// note writes s as a line of its own, after finishing a half-written line.
func (l *logSink) note(s string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.finishLine()
	l.emit([]byte(s + "\n"))
	l.atStart = true
}

func (l *logSink) flush() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.finishLine()
}

func (l *logSink) finishLine() {
	switch {
	case l.prefix != "" && len(l.part) > 0:
		l.emit(append(l.part, '\n'))
		l.part = nil
	case l.prefix == "" && !l.atStart:
		_, _ = io.WriteString(l.w, "\n")
		l.atStart = true
	}
}

// ---- conclude: artifacts, output, exit code ------------------------------------

// conclude ends the command after submit and follow returned err.
func (s *runSession) conclude(ctx context.Context, err error) int {
	if err != nil {
		return s.abort(ctx, err)
	}
	// The run is over: artifacts, with a context the interrupt no longer owns.
	lists, artErr := s.collectArtifacts(ctx, s.last)
	code := runExit(s.last)
	if code == exitOK && artErr != nil {
		s.notef("%v", artErr)
		code = exitInfra
	}
	s.report(code, lists)
	return code
}

// abort ends the command on an error: an interrupt, a superseded run, or a
// failure to reach or use the hub.
func (s *runSession) abort(ctx context.Context, err error) int {
	code := codeFor(err)
	switch {
	case code == exitInterrupted:
		if s.submitted && !s.opts.detach { // --attach never cancels
			s.cancelOwn()
		}
		s.notef("interrupted")
	case errors.Is(err, errSuperseded):
		s.notef("%v", err)
		// The run's final state names the run that superseded it.
		if run, e := s.c.run(context.WithoutCancel(ctx), s.runID, -1); e == nil {
			s.last = run
		}
	default:
		fmt.Fprintf(s.stderr, "ciproxy run: %v\n", err)
	}
	s.report(code, nil)
	return code
}

// cancelOwn cancels the run this invocation submitted, within a few seconds.
func (s *runSession) cancelOwn() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if run, err := s.c.cancel(ctx, s.runID); err != nil {
		var he *hubError
		if !errors.As(err, &he) || he.Code != wire.CodeStale { // stale: it had already ended
			s.notef("could not cancel run %s: %v", s.runID, err)
		}
	} else {
		s.last = run
		s.notef("run %s canceled", s.runID)
	}
}

// report prints the outcome: the JSON object on stdout with --json, else a
// summary on stderr. Before a run exists there is nothing to report.
func (s *runSession) report(code int, lists map[string][]wire.Artifact) {
	if s.runID == "" {
		return
	}
	run := s.last
	if run.ID == "" {
		run.ID = s.runID
		run.State = wire.RunActive
	}
	if s.opts.json {
		_ = writeJSON(s.stdout, buildRunOutput(run, lists, code))
		return
	}
	printRunSummary(s.stderr, run, code)
}

// collectArtifacts lists each leg's artifacts and, with --out, downloads them
// to <out>/<job>/. An incomplete result attempt (§3.1 step 5) or a failed
// download is an error: the files the caller asked for are not all there.
func (s *runSession) collectArtifacts(ctx context.Context, run wire.Run) (map[string][]wire.Artifact, error) {
	ctx = context.WithoutCancel(ctx)
	lists := map[string][]wire.Artifact{}
	var errs []error
	for _, l := range run.Legs {
		if l.ResultAttemptID == "" {
			continue
		}
		list, err := s.c.artifacts(ctx, run.ID, l.Job)
		if err != nil {
			errs = append(errs, fmt.Errorf("artifacts of %s: %w", l.Job, err))
			continue
		}
		lists[l.Job] = list.Artifacts
		if s.opts.out == "" {
			continue
		}
		if a := resultAttempt(l); a != nil && a.ID == l.ResultAttemptID && a.ArtifactsState == wire.ArtifactsIncomplete {
			errs = append(errs, fmt.Errorf("artifacts of %s are incomplete: the provider could not deliver all of them", l.Job))
		}
		if err := s.download(ctx, run.ID, l.Job, list.Artifacts); err != nil {
			errs = append(errs, fmt.Errorf("artifacts of %s: %w", l.Job, err))
		}
	}
	if s.opts.out == "" {
		return lists, nil // without --out a failed listing only leaves the JSON list empty
	}
	return lists, errors.Join(errs...)
}

func (s *runSession) download(ctx context.Context, runID, job string, list []wire.Artifact) error {
	if len(list) == 0 {
		return nil
	}
	dir := filepath.Join(s.opts.out, job)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	root, err := os.OpenRoot(dir) // no artifact path can leave dir, whatever the hub sends
	if err != nil {
		return err
	}
	defer root.Close()
	for _, a := range list {
		name := filepath.FromSlash(a.Path)
		if !filepath.IsLocal(name) {
			return fmt.Errorf("the hub listed an unsafe path %q", a.Path)
		}
		if d := filepath.Dir(name); d != "." {
			if err := root.MkdirAll(d, 0o755); err != nil {
				return err
			}
		}
		f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
		if err != nil {
			return err
		}
		err = s.c.artifact(ctx, runID, job, a.Path, f)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return fmt.Errorf("%s: %w", a.Path, err)
		}
	}
	return nil
}
