package mock

import (
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/SaadoGit/ciproxy/internal/provider"
)

// Clock is a manually advanced clock for a Vendor: pass Clock.Now to
// NewVendor and move time with Advance. It is safe for concurrent use.
type Clock struct {
	mu sync.Mutex
	t  time.Time
}

// NewClock returns a Clock standing at start.
func NewClock(start time.Time) *Clock { return &Clock{t: start} }

// Now returns the current fake time.
func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

// Advance moves the fake time forward by d.
func (c *Clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// File is one artifact a build produces.
type File struct {
	Name string
	Data []byte
}

// Fail scripts a run of consecutive failures of one call: the next Times calls
// return a *provider.Error with this class (empty means transient), Definite
// flag and RetryAfter, then the call succeeds again.
type Fail struct {
	Times      int
	Class      provider.ErrClass
	Definite   bool
	RetryAfter time.Duration
}

func (f *Fail) take() error {
	if f.Times <= 0 {
		return nil
	}
	f.Times--
	class := f.Class
	if class == "" {
		class = provider.ClassTransient
	}
	return &provider.Error{Class: class, Definite: f.Definite, RetryAfter: f.RetryAfter, Err: errors.New("mock: scripted failure")}
}

// ReconcileMode is how the vendor answers Reconcile.
type ReconcileMode int

const (
	// ReconcileByAttempt returns the builds created for the request's
	// AttemptID (a vendor that can correlate). The zero value.
	ReconcileByAttempt ReconcileMode = iota
	// ReconcileByWindow returns every build created at or after
	// DispatchRequest.CreatedAt, other attempts' included (a vendor that can
	// only list a time window): the hub must drop foreign ExternalIDs.
	ReconcileByWindow
	// ReconcileUnsupported makes Reconcile return provider.ErrUnsupported.
	ReconcileUnsupported
)

// Script is what the vendor does for one attempt. The zero Script is a build
// that passes at once with exit code 0. A Script is copied when it is set;
// Log and Artifacts are shared by reference and must not be mutated.
//
// The timeline fields (QueueDelay, Duration, Phase, VendorCancel*) are fixed
// when a build is created. Every other field is read live and may be changed
// with Vendor.Update while the attempt runs.
type Script struct {
	QueueDelay time.Duration  // queued until this long after creation
	Duration   time.Duration  // running for this long after QueueDelay
	Phase      provider.Phase // terminal phase; "" = passed
	ExitCode   int            // reported for a failed build; 0 is reported as 1
	Detail     string         // Progress.Detail of the terminal snapshot

	ObservedCommit string   // "" = the request's commit; reported once the build runs
	BilledMinutes  *float64 // provider-reported minutes of the terminal snapshot
	Log            []byte
	Artifacts      []File

	CancelDelay       time.Duration // Cancel takes effect this long after the call
	CancelUnsupported bool          // Cancel returns provider.ErrUnsupported
	VendorCancel      bool          // the vendor cancels the build itself, unasked...
	VendorCancelAfter time.Duration // ...this long after it starts running

	DispatchFail Fail // fails before any build exists; Definite decides the error's kind
	DropReplies  int  // next N Dispatch calls create the build, then fail ambiguously
	PollFail     Fail
	LogFail      Fail
	ArtifactFail Fail
	Reconcile    ReconcileMode
}

// Vendor is the simulated CI service behind one or more Providers: it owns
// every build, the scripts and the fault counters, and keeps them across
// Provider values, so a fresh Provider over the same Vendor is a restarted hub.
// The Provider itself stays stateless (W5). Safe for concurrent use.
//
// A script is chosen when an attempt is first seen: SetAttempt, else SetJob
// for the job's name, else SetDefault, else the zero Script.
type Vendor struct {
	mu       sync.Mutex
	now      func() time.Time
	def      Script
	jobs     map[string]Script
	attempts map[string]*attempt
	builds   []*build
	byID     map[string]*build
}

type attempt struct {
	id      string
	script  Script
	seeded  bool
	pending []func(*Script) // Updates made before the script was chosen
}

type build struct {
	id         string
	a          *attempt
	commit     string
	created    time.Time
	start, end time.Time
	phase      provider.Phase // terminal phase reached at end
}

// handleData is the adapter-private part of a Handle: what Poll needs besides
// the ExternalID.
type handleData struct {
	AttemptID string `json:"attempt_id"`
}

// NewVendor returns an empty vendor measuring time with now (nil = time.Now).
func NewVendor(now func() time.Time) *Vendor {
	if now == nil {
		now = time.Now
	}
	return &Vendor{now: now, jobs: map[string]Script{}, attempts: map[string]*attempt{}, byID: map[string]*build{}}
}

// SetDefault sets the script of attempts with no job or attempt script.
func (v *Vendor) SetDefault(s Script) { v.lock(func() { v.def = s }) }

// SetJob sets the script of attempts whose Job.Name is job.
func (v *Vendor) SetJob(job string, s Script) { v.lock(func() { v.jobs[job] = s }) }

// SetAttempt sets the script of one attempt, replacing any earlier script and
// pending Update.
func (v *Vendor) SetAttempt(id string, s Script) {
	v.lock(func() { a := v.touch(id); a.script, a.seeded, a.pending = s, true, nil })
}

// Update changes the script of an attempt: fn runs at once on a live attempt,
// or just after its script is chosen when the attempt has not been seen yet.
func (v *Vendor) Update(id string, fn func(*Script)) {
	v.lock(func() {
		if a := v.touch(id); a.seeded {
			fn(&a.script)
		} else {
			a.pending = append(a.pending, fn)
		}
	})
}

// Finish ends every build of the attempt still running or queued, now, in
// the given terminal phase.
func (v *Vendor) Finish(id string, phase provider.Phase) {
	mustTerminal(phase)
	v.lock(func() {
		now := v.now()
		for _, b := range v.builds {
			if b.a.id == id && now.Before(b.end) {
				b.stop(now, phase)
			}
		}
	})
}

// Builds returns the number of builds the vendor created.
func (v *Vendor) Builds() int {
	n := 0
	v.lock(func() { n = len(v.builds) })
	return n
}

// BuildsFor returns the number of builds created for one attempt.
func (v *Vendor) BuildsFor(id string) int {
	n := 0
	v.lock(func() {
		for _, b := range v.builds {
			if b.a.id == id {
				n++
			}
		}
	})
	return n
}

func (v *Vendor) lock(fn func()) {
	v.mu.Lock()
	defer v.mu.Unlock()
	fn()
}

func (v *Vendor) touch(id string) *attempt {
	a := v.attempts[id]
	if a == nil {
		a = &attempt{id: id}
		v.attempts[id] = a
	}
	return a
}

// seed returns the attempt with its script chosen. Callers hold v.mu.
func (v *Vendor) seed(id, job string) *attempt {
	a := v.touch(id)
	if !a.seeded {
		a.script = v.def
		if s, ok := v.jobs[job]; ok {
			a.script = s
		}
		for _, fn := range a.pending {
			fn(&a.script)
		}
		a.seeded, a.pending = true, nil
	}
	return a
}

func (v *Vendor) dispatch(req provider.DispatchRequest) (provider.Handle, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	a := v.seed(req.AttemptID, req.Job.Name)
	if err := a.script.DispatchFail.take(); err != nil {
		return provider.Handle{}, err
	}
	b := v.create(a, req)
	if a.script.DropReplies > 0 {
		a.script.DropReplies--
		return provider.Handle{}, &provider.Error{Class: provider.ClassTransient, Err: errors.New("mock: dispatch reply lost")}
	}
	return b.handle(), nil
}

func (v *Vendor) create(a *attempt, req provider.DispatchRequest) *build {
	s := a.script
	phase := s.Phase
	if phase == "" {
		phase = provider.PhasePassed
	}
	mustTerminal(phase)
	now := v.now()
	b := &build{id: fmt.Sprintf("mock-%d", len(v.builds)+1), a: a, commit: req.Commit, created: now}
	b.start = now.Add(s.QueueDelay)
	b.end, b.phase = b.start.Add(s.Duration), phase
	if c := b.start.Add(s.VendorCancelAfter); s.VendorCancel && !c.After(b.end) {
		b.end, b.phase = c, provider.PhaseCanceled
	}
	v.builds = append(v.builds, b)
	v.byID[b.id] = b
	return b
}

func (v *Vendor) reconcile(req provider.DispatchRequest) ([]provider.Handle, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	a := v.seed(req.AttemptID, req.Job.Name)
	var hs []provider.Handle
	switch a.script.Reconcile {
	case ReconcileUnsupported:
		return nil, provider.ErrUnsupported
	case ReconcileByWindow:
		for _, b := range v.builds {
			if !b.created.Before(req.CreatedAt) {
				hs = append(hs, b.handle())
			}
		}
	default:
		for _, b := range v.builds {
			if b.a == a {
				hs = append(hs, b.handle())
			}
		}
	}
	return hs, nil
}

func (v *Vendor) poll(h provider.Handle) (provider.Progress, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	b, err := v.lookup(h)
	if err != nil {
		return provider.Progress{}, err
	}
	if err := b.a.script.PollFail.take(); err != nil {
		return provider.Progress{}, err
	}
	return b.progress(v.now()), nil
}

func (v *Vendor) cancel(h provider.Handle) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	b, err := v.lookup(h)
	if err != nil {
		return err
	}
	if b.a.script.CancelUnsupported {
		return provider.ErrUnsupported
	}
	if at := v.now().Add(b.a.script.CancelDelay); at.Before(b.end) {
		b.stop(at, provider.PhaseCanceled)
	}
	return nil
}

// log returns the scripted log; needTerminal makes a build still running an error.
func (v *Vendor) log(h provider.Handle, needTerminal bool) ([]byte, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	b, err := v.lookup(h)
	if err != nil {
		return nil, err
	}
	if needTerminal && v.now().Before(b.end) {
		return nil, errNotTerminal
	}
	if err := b.a.script.LogFail.take(); err != nil {
		return nil, err
	}
	return b.a.script.Log, nil
}

func (v *Vendor) artifacts(h provider.Handle) ([]File, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	b, err := v.lookup(h)
	if err != nil {
		return nil, err
	}
	if v.now().Before(b.end) {
		return nil, errNotTerminal
	}
	if err := b.a.script.ArtifactFail.take(); err != nil {
		return nil, err
	}
	return b.a.script.Artifacts, nil
}

var errNotTerminal = &provider.Error{Class: provider.ClassInvalid, Definite: true, Err: errors.New("mock: build is not terminal yet")}

// lookup finds the build of a handle and checks the adapter-private Data.
func (v *Vendor) lookup(h provider.Handle) (*build, error) {
	b := v.byID[h.ExternalID]
	if b == nil {
		return nil, provider.ErrNotFound
	}
	var d handleData
	if err := json.Unmarshal(h.Data, &d); err != nil || d.AttemptID != b.a.id {
		return nil, &provider.Error{Class: provider.ClassInvalid, Definite: true, Err: errors.New("mock: handle data does not match the build")}
	}
	return b, nil
}

func (b *build) handle() provider.Handle {
	data, _ := json.Marshal(handleData{AttemptID: b.a.id})
	return provider.Handle{ExternalID: b.id, URL: "https://ci.example.internal/builds/" + b.id, Data: data}
}

// stop ends the build at t in phase.
func (b *build) stop(t time.Time, phase provider.Phase) {
	b.end, b.phase = t, phase
	if b.start.After(t) {
		b.start = t
	}
}

func (b *build) progress(now time.Time) provider.Progress {
	s := &b.a.script
	p := provider.Progress{Phase: provider.PhaseQueued}
	if !now.Before(b.start) {
		p.Phase, p.StartedAt, p.ObservedCommit = provider.PhaseRunning, b.start, b.commit
		if s.ObservedCommit != "" {
			p.ObservedCommit = s.ObservedCommit
		}
	}
	if now.Before(b.end) {
		return p
	}
	p.Phase, p.FinishedAt, p.Detail = b.phase, b.end, s.Detail
	if s.BilledMinutes != nil {
		m := *s.BilledMinutes
		p.BilledMinutes = &m
	}
	switch b.phase {
	case provider.PhasePassed:
		p.ExitCode = new(int)
	case provider.PhaseFailed:
		code := s.ExitCode
		if code == 0 {
			code = 1
		}
		p.ExitCode = &code
	}
	return p
}

func mustTerminal(p provider.Phase) {
	switch p {
	case provider.PhasePassed, provider.PhaseFailed, provider.PhaseCanceled, provider.PhaseInfraError:
	default:
		panic(fmt.Sprintf("mock: phase %q is not terminal", p))
	}
}
