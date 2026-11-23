// Package codemagic is the Codemagic adapter (DESIGN §7.4): RefTip, LogAfter,
// ResultFile. Facts about the vendor's API and how each was checked are in
// docs/providers/codemagic.md.
package codemagic

import (
	"archive/zip"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/ciproxy/ciproxy/internal/config"
	"github.com/ciproxy/ciproxy/internal/fsstore"
	"github.com/ciproxy/ciproxy/internal/provider"
	"github.com/ciproxy/ciproxy/internal/stubs"
)

const (
	defaultBaseURL   = "https://api.codemagic.io"
	reconcileSkew    = 2 * time.Minute // clock difference allowed between the hub's CreatedAt and the vendor's createdAt
	maxArtifactFiles = 2000            // DESIGN §5.6
	defaultMaxMB     = 500             // config's limits.artifact_max_mb default
)

// Options are what the registry passes besides the config entry.
type Options struct {
	BaseURL       string                           // default https://api.codemagic.io
	Resolve       func(ref string) (string, error) // config.Config.Resolve; required
	Clock         func() time.Time                 // default time.Now
	MaxArtifactMB int                              // expanded bytes one attempt's artifacts may take; default 500
}

// Adapter is one configured Codemagic provider. It holds no job state.
type Adapter struct {
	entry    config.Provider
	http     *provider.HTTPClient
	base     *url.URL
	now      func() time.Time
	maxBytes int64
}

// New resolves the token once and returns the adapter.
func New(entry config.Provider, opts Options) (*Adapter, error) {
	if entry.Type != config.TypeCodemagic {
		return nil, fmt.Errorf("codemagic: provider %q has type %q", entry.ID, entry.Type)
	}
	if opts.Resolve == nil {
		return nil, errors.New("codemagic: Options.Resolve is required")
	}
	token, err := opts.Resolve(entry.Token)
	if err != nil {
		return nil, fmt.Errorf("codemagic: provider %q token: %w", entry.ID, err)
	}
	baseURL := cmp.Or(opts.BaseURL, defaultBaseURL)
	client, err := provider.NewHTTPClient(baseURL, func(h http.Header) error { h.Set("x-auth-token", token); return nil })
	if err != nil {
		return nil, err
	}
	base, _ := url.Parse(baseURL) // NewHTTPClient accepted it
	a := &Adapter{entry: entry, http: client, base: base, now: opts.Clock, maxBytes: int64(cmp.Or(opts.MaxArtifactMB, defaultMaxMB)) << 20}
	if a.now == nil {
		a.now = time.Now
	}
	client.Now = a.now
	client.Timeout = 5 * time.Minute // an artifact on the API origin is read through Do, body included
	return a, nil
}

// Info is static.
func (a *Adapter) Info() provider.Info {
	return provider.Info{ID: a.entry.ID, Type: config.TypeCodemagic, Trust: provider.TrustHostedCI, Priority: a.entry.Priority,
		Ref: provider.RefTip, Logs: provider.LogAfter, ResultFile: true}
}

// build is the part of Codemagic's build object this adapter reads. The list
// reports a YAML workflow's key as fileWorkflowId and leaves workflowId null.
type build struct {
	ID             string     `json:"_id"`
	AppID          string     `json:"appId"`
	WorkflowID     string     `json:"workflowId"`
	FileWorkflowID string     `json:"fileWorkflowId"`
	Branch         string     `json:"branch"`
	Status         string     `json:"status"`
	CreatedAt      *time.Time `json:"createdAt"`
	StartedAt      *time.Time `json:"startedAt"`
	FinishedAt     *time.Time `json:"finishedAt"`
	Commit         struct {
		Hash string `json:"hash"`
	} `json:"commit"`
	BuildActions []struct {
		Name   string `json:"name"`
		LogURL string `json:"logUrl"`
	} `json:"buildActions"`
	Artefacts []struct {
		Name string `json:"name"`
		URL  string `json:"url"`
	} `json:"artefacts"`
}

// handleData is Handle.Data: identifiers only.
type handleData struct {
	BuildID    string `json:"build_id"`
	AppID      string `json:"app_id"`
	WorkflowID string `json:"workflow_id"`
}

func newHandle(app, workflow, id string) provider.Handle {
	raw, _ := json.Marshal(handleData{BuildID: id, AppID: app, WorkflowID: workflow})
	return provider.Handle{ExternalID: id, URL: "https://codemagic.io/app/" + url.PathEscape(app) + "/build/" + url.PathEscape(id), Data: raw}
}

// target is the app and workflow the configuration maps req to.
func (a *Adapter) target(req provider.DispatchRequest) (app, workflow string, err error) {
	invalid := func(format string, args ...any) error {
		return &provider.Error{Class: provider.ClassInvalid, Definite: true, Err: fmt.Errorf(format, args...)}
	}
	p, ok := a.entry.Projects[req.Project]
	switch key := req.Platform.OS + "/" + req.Platform.Arch; {
	case !ok:
		return "", "", invalid("provider %s has no project %q", a.entry.ID, req.Project)
	case p.Workflows[key] == "":
		return "", "", invalid("provider %s project %q has no workflow for %s", a.entry.ID, req.Project, key)
	case req.Ref == "":
		return "", "", invalid("no branch to build")
	default:
		return p.AppID, p.Workflows[key], nil
	}
}

func (a *Adapter) getJSON(ctx context.Context, ref string, out any) error {
	req, err := a.http.NewJSONRequest(ctx, http.MethodGet, ref, nil)
	if err != nil {
		return &provider.Error{Class: provider.ClassInvalid, Definite: true, Err: err}
	}
	_, _, err = a.http.DoJSON(req, out)
	return err
}

// statusOf returns the HTTP status inside err, or 0.
func statusOf(err error) int {
	var se *provider.StatusError
	if errors.As(err, &se) {
		return se.Status
	}
	return 0
}

func (a *Adapter) getBuild(ctx context.Context, id string) (build, error) {
	var out struct {
		Build build `json:"build"`
	}
	if err := a.getJSON(ctx, "builds/"+url.PathEscape(id), &out); err != nil {
		if statusOf(err) == http.StatusNotFound {
			err = fmt.Errorf("%w: %w", provider.ErrNotFound, err)
		}
		return build{}, err
	}
	if out.Build.ID == "" {
		return build{}, &provider.Error{Class: provider.ClassTransient, Err: errors.New("reply has no build")}
	}
	return out.Build, nil
}

// Probe checks that every configured app exists. Codemagic does not list the
// workflows of a codemagic.yaml app, so workflows are not checked.
func (a *Adapter) Probe(ctx context.Context) (provider.Status, error) {
	st := provider.Status{Platforms: []provider.Platform{}}
	checked := map[string]bool{}
	for _, name := range slices.Sorted(maps.Keys(a.entry.Projects)) {
		p := a.entry.Projects[name]
		for key := range p.Workflows {
			osName, arch, _ := strings.Cut(key, "/")
			if pl := (provider.Platform{OS: osName, Arch: arch}); !slices.Contains(st.Platforms, pl) {
				st.Platforms = append(st.Platforms, pl)
			}
		}
		if checked[p.AppID] {
			continue
		}
		checked[p.AppID] = true
		var out struct {
			Application struct {
				Name string `json:"appName"`
			} `json:"application"`
		}
		if err := a.getJSON(ctx, "apps/"+url.PathEscape(p.AppID), &out); err != nil {
			return st, fmt.Errorf("project %s: app %s: %w", name, p.AppID, err)
		}
		st.Detail = append(st.Detail, fmt.Sprintf("%s: app %s (%s) found", name, p.AppID, out.Application.Name))
	}
	slices.SortFunc(st.Platforms, func(x, y provider.Platform) int {
		return cmp.Or(strings.Compare(x.OS, y.OS), strings.Compare(x.Arch, y.Arch))
	})
	return st, nil
}

// Dispatch starts a build of req.Ref with the attempt in its variables.
func (a *Adapter) Dispatch(ctx context.Context, req provider.DispatchRequest) (provider.Handle, error) {
	app, workflow, err := a.target(req)
	if err != nil {
		return provider.Handle{}, err
	}
	hreq, err := a.http.NewJSONRequest(ctx, http.MethodPost, "builds", map[string]any{
		"appId": app, "workflowId": workflow, "branch": req.Ref,
		"environment": map[string]any{"variables": stubs.CodemagicVariables(req.AttemptID, req.Job.Name, req.Commit)},
	})
	if err != nil {
		return provider.Handle{}, &provider.Error{Class: provider.ClassInvalid, Definite: true, Err: err}
	}
	var out struct {
		BuildID string `json:"buildId"`
	}
	if _, _, err := a.http.DoJSON(hreq, &out); err != nil {
		return provider.Handle{}, err
	}
	if out.BuildID == "" { // accepted, but we cannot tell which build: ambiguous, the hub reconciles
		return provider.Handle{}, &provider.Error{Class: provider.ClassTransient, Err: errors.New("reply has no buildId")}
	}
	return newHandle(app, workflow, out.BuildID), nil
}

// Reconcile lists the builds of the app and branch, which is all the list
// filters on, and keeps those of the workflow created since the attempt. The
// list payload does not carry a build's variables, so it cannot tell which
// candidate carries this attempt: the hub applies exactly-one. A build whose
// workflow the list does not name could be ours: ErrUnsupported.
func (a *Adapter) Reconcile(ctx context.Context, req provider.DispatchRequest) ([]provider.Handle, error) {
	app, workflow, err := a.target(req)
	if err != nil {
		return nil, err
	}
	var out struct {
		Builds []build `json:"builds"`
	}
	if err := a.getJSON(ctx, "builds?"+url.Values{"appId": {app}, "branch": {req.Ref}}.Encode(), &out); err != nil {
		if s := statusOf(err); s == http.StatusNotFound || s == http.StatusMethodNotAllowed || s == http.StatusNotImplemented {
			err = fmt.Errorf("%w: the builds list: %w", provider.ErrUnsupported, err)
		}
		return nil, err
	}
	since := req.CreatedAt.Add(-reconcileSkew)
	var hs []provider.Handle
	for _, b := range out.Builds {
		if b.AppID != app || b.Branch != req.Ref || b.CreatedAt == nil || b.CreatedAt.Before(since) {
			continue
		}
		switch id := cmp.Or(b.WorkflowID, b.FileWorkflowID); id {
		case "":
			return nil, fmt.Errorf("%w: build %s of the window names no workflow", provider.ErrUnsupported, b.ID)
		case workflow:
			hs = append(hs, newHandle(app, workflow, b.ID))
		}
	}
	return hs, nil
}

// Poll maps the build's status (DESIGN §7.4). Times come from the payload.
func (a *Adapter) Poll(ctx context.Context, h provider.Handle) (provider.Progress, error) {
	b, err := a.getBuild(ctx, h.ExternalID)
	if err != nil {
		return provider.Progress{}, err
	}
	p := provider.Progress{Detail: b.Status}
	switch b.Status {
	case "finished":
		p.Phase = provider.PhasePassed
	case "failed", "timeout":
		p.Phase = provider.PhaseFailed
	case "canceled":
		p.Phase = provider.PhaseCanceled
	case "skipped":
		p.Phase = provider.PhaseInfraError
	case "queued", "initializing", "waiting":
		p.Phase = provider.PhaseQueued
	default: // preparing, fetching, testing, building, publishing, finishing, and any status not yet known
		p.Phase = provider.PhaseRunning
	}
	if b.Status == "timeout" {
		p.Detail = "timeout"
	}
	if len(b.Commit.Hash) >= 40 { // a full hash only: an abbreviation must not look like a mismatch
		p.ObservedCommit = b.Commit.Hash
	}
	if b.StartedAt != nil {
		p.StartedAt = *b.StartedAt
	}
	if p.Phase != provider.PhaseQueued && p.Phase != provider.PhaseRunning {
		switch { // the same answer on every poll of a terminal build
		case b.FinishedAt != nil:
			p.FinishedAt = *b.FinishedAt
		case b.CreatedAt != nil:
			p.FinishedAt = *b.CreatedAt
		default:
			p.FinishedAt = a.now()
		}
	}
	return p, nil
}

// Cancel asks Codemagic to stop the build. 200 accepts it and 208 says it had
// already finished: both are fine, the hub polls to the terminal state.
func (a *Adapter) Cancel(ctx context.Context, h provider.Handle) error {
	req, err := a.http.NewJSONRequest(ctx, http.MethodPost, "builds/"+url.PathEscape(h.ExternalID)+"/cancel", nil)
	if err != nil {
		return &provider.Error{Class: provider.ClassInvalid, Definite: true, Err: err}
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.http.Do(req)
	if err != nil {
		if statusOf(err) == http.StatusNotFound {
			err = fmt.Errorf("%w: %w", provider.ErrNotFound, err)
		}
		return err
	}
	return resp.Body.Close()
}

// open fetches a URL the build payload named: on the API origin through the
// credentialed client (Codemagic's artifact URLs need the token), anywhere
// else through the credential-free Download.
func (a *Adapter) open(ctx context.Context, raw string) (*http.Response, error) {
	invalid := &provider.Error{Class: provider.ClassInvalid, Definite: true, Err: errors.New("not a valid URL in the build")}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, invalid
	}
	if u.IsAbs() && (u.Scheme != a.base.Scheme || !strings.EqualFold(u.Host, a.base.Host)) {
		return a.http.Download(ctx, raw)
	}
	req, err := a.http.NewRequest(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return nil, invalid
	}
	return a.http.Do(req)
}

// tail remembers the last byte written, so each step's log ends on a newline.
type tail struct {
	io.Writer
	last byte
}

func (t *tail) Write(p []byte) (int, error) {
	if len(p) > 0 {
		t.last = p[len(p)-1]
	}
	return t.Writer.Write(p)
}

// StreamLogs writes the log of each step, under a header with its name.
func (a *Adapter) StreamLogs(ctx context.Context, h provider.Handle, w io.Writer) error {
	b, err := a.getBuild(ctx, h.ExternalID)
	if err != nil {
		return err
	}
	for _, step := range b.BuildActions {
		if step.LogURL == "" {
			continue
		}
		resp, err := a.open(ctx, step.LogURL)
		if err != nil {
			return err
		}
		t := &tail{Writer: w, last: '\n'}
		_, err = fmt.Fprintf(t, "==> %s <==\n", step.Name)
		if err == nil {
			_, err = io.Copy(t, resp.Body)
		}
		resp.Body.Close()
		if err == nil && t.last != '\n' {
			_, err = io.WriteString(w, "\n")
		}
		if err != nil {
			return fmt.Errorf("codemagic: step log %q: %w", step.Name, err)
		}
	}
	return nil
}

// FetchArtifacts downloads the build's artifacts into dir. The artifact the
// stub publishes the output directory as, ciproxy-out.zip, is extracted; any
// other artifact is saved as a file of its name. One build is one attempt, so
// every artifact of it belongs to the attempt.
func (a *Adapter) FetchArtifacts(ctx context.Context, h provider.Handle, dir string) ([]provider.Artifact, error) {
	b, err := a.getBuild(ctx, h.ExternalID)
	if err != nil {
		return nil, err
	}
	var arts []provider.Artifact
	for _, art := range b.Artefacts {
		if art.URL == "" {
			continue
		}
		resp, err := a.open(ctx, art.URL)
		if err != nil {
			return nil, err
		}
		var got []provider.Artifact
		if name := path.Base(strings.ReplaceAll(art.Name, "\\", "/")); name == stubs.OutDir+".zip" {
			got, err = a.extract(resp.Body, dir)
		} else {
			got, err = a.save(resp.Body, dir, name)
		}
		resp.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("codemagic: artifact %q: %w", art.Name, err)
		}
		arts = append(arts, got...)
	}
	return arts, nil
}

// save writes body to dir/name through os.Root.
func (a *Adapter) save(body io.Reader, dir, name string) ([]provider.Artifact, error) {
	if name == "." || name == ".." || name == "/" {
		return nil, errors.New("no file name")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, err
	}
	n, err := io.Copy(f, io.LimitReader(body, a.maxBytes+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && n > a.maxBytes {
		err = fsstore.ErrTooLarge
	}
	if err != nil {
		root.Remove(name)
		return nil, err
	}
	return []provider.Artifact{{Name: name, Size: n}}, nil
}

// extract spools the zip to a temporary file (it needs random access) and
// unpacks it into dir by the rules of fsstore.ExtractZipDir.
func (a *Adapter) extract(body io.Reader, dir string) ([]provider.Artifact, error) {
	tmp, err := os.CreateTemp("", "ciproxy-codemagic-*.zip")
	if err != nil {
		return nil, err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	n, err := io.Copy(tmp, io.LimitReader(body, a.maxBytes+1))
	if err == nil && n > a.maxBytes {
		err = fsstore.ErrTooLarge
	}
	if err != nil {
		return nil, err
	}
	zr, err := zip.NewReader(tmp, n)
	if err != nil {
		return nil, err
	}
	if _, err := fsstore.ExtractZipDir(dir, zr, maxArtifactFiles, a.maxBytes); err != nil {
		return nil, err
	}
	var arts []provider.Artifact
	for _, f := range zr.File {
		if name := strings.ReplaceAll(f.Name, "\\", "/"); !strings.HasSuffix(name, "/") {
			arts = append(arts, provider.Artifact{Name: name, Size: int64(f.UncompressedSize64)})
		}
	}
	return arts, nil
}
