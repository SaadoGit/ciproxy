// Package githubactions is the github-actions adapter (DESIGN §7.2): it
// dispatches the generated workflow_dispatch stub, reconciles an ambiguous
// dispatch by run name, polls with ETags, and fetches logs and the artifact zip.
// Every request goes through provider.HTTPClient, so the token reaches only the
// API origin (I8). See docs/providers/github-actions.md.
package githubactions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/SaadoGit/ciproxy/internal/config"
	"github.com/SaadoGit/ciproxy/internal/provider"
	"github.com/SaadoGit/ciproxy/internal/stubs"
)

// DefaultBaseURL is the GitHub REST API origin.
const DefaultBaseURL = "https://api.github.com"

const (
	apiVersion     = "2022-11-28"
	perPage        = 100
	maxPages       = 10 // GitHub caps a filtered search at 1,000 results anyway
	reconcileSlack = 2 * time.Minute
	etagCacheMax   = 256
)

// Options are the adapter's injected dependencies.
type Options struct {
	BaseURL string                           // default DefaultBaseURL; tests point it at httptest
	Resolve func(ref string) (string, error) // config.Config.Resolve: turns entry.Token into the token
	Clock   func() time.Time                 // nil is time.Now; reads rate-limit reset headers
}

// Adapter is the github-actions provider. It holds configuration and a poll
// cache, never job state (W5): everything needed to find a run again is in
// Handle.Data.
type Adapter struct {
	info    provider.Info
	entry   config.Provider
	weights map[string]float64 // quota.weights, "os" or "os/arch" -> multiplier
	labels  map[string]string  // runner label -> "os/arch", to weight a job by its labels
	api, dl *provider.HTTPClient

	// mu guards cache. The cache holds the last ETag and Progress per run ID so
	// a 304 can reuse the last answer. It is a cache, not job state: losing it
	// (a restart) only means the next Poll sends no If-None-Match.
	mu    sync.Mutex
	cache map[string]cachedPoll
}

type cachedPoll struct {
	etag string
	prog provider.Progress
}

var _ provider.Provider = (*Adapter)(nil)

// data is Handle.Data: where the run lives, never a credential or signed URL.
type data struct {
	Repo     string `json:"repo"`
	Workflow string `json:"workflow"`
	RunID    int64  `json:"run_id"`
	Attempt  string `json:"attempt"` // names the artifact (stubs.ArtifactName)
}

// New builds the adapter for one github-actions config entry.
func New(entry config.Provider, opts Options) (*Adapter, error) {
	if opts.Resolve == nil {
		return nil, errors.New("githubactions: Options.Resolve is required")
	}
	token, err := opts.Resolve(entry.Token)
	if err != nil {
		return nil, fmt.Errorf("githubactions: provider %s token: %w", entry.ID, err)
	}
	for _, name := range slices.Sorted(maps.Keys(entry.Projects)) {
		if p := entry.Projects[name]; strings.Count(p.Repo, "/") != 1 || p.Workflow == "" || p.DefaultBranch == "" {
			return nil, fmt.Errorf("githubactions: provider %s project %s: want repo owner/name, workflow and default_branch", entry.ID, name)
		}
	}
	base := DefaultBaseURL
	if opts.BaseURL != "" {
		base = opts.BaseURL
	}
	api, err := provider.NewHTTPClient(base, func(h http.Header) error {
		h.Set("Authorization", "Bearer "+token)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("githubactions: %w", err)
	}
	if opts.Clock != nil {
		api.Now = opts.Clock
	}
	dl := *api // same origin and credential, but a long timeout for log and zip bodies
	dl.Timeout = 15 * time.Minute

	a := &Adapter{
		info: provider.Info{ID: entry.ID, Type: config.TypeGitHubActions, Trust: provider.TrustHostedCI, Priority: entry.Priority,
			Ref: provider.RefReachable, Logs: provider.LogAfter, ResultFile: true},
		entry: entry, weights: map[string]float64{}, labels: map[string]string{},
		api: api, dl: &dl, cache: map[string]cachedPoll{},
	}
	if entry.Quota != nil {
		for k, w := range entry.Quota.Weights {
			a.weights[k] = float64(w)
		}
	}
	for _, k := range slices.Sorted(maps.Keys(entry.Runners)) {
		if _, dup := a.labels[entry.Runners[k]]; !dup {
			a.labels[entry.Runners[k]] = k
		}
	}
	return a, nil
}

// Info is static.
func (a *Adapter) Info() provider.Info { return a.info }

// Probe checks that each configured workflow exists, reports the platforms of
// `runners` and the rate-limit headers of the last answer.
func (a *Adapter) Probe(ctx context.Context) (provider.Status, error) {
	st := provider.Status{SlotsTotal: a.entry.MaxConcurrent, SlotsFree: a.entry.MaxConcurrent}
	for _, k := range slices.Sorted(maps.Keys(a.entry.Runners)) {
		os, arch, _ := strings.Cut(k, "/")
		st.Platforms = append(st.Platforms, provider.Platform{OS: os, Arch: arch})
	}
	for _, name := range slices.Sorted(maps.Keys(a.entry.Projects)) {
		p := a.entry.Projects[name]
		var wf struct {
			State string `json:"state"`
		}
		_, hdr, err := a.call(ctx, http.MethodGet, workflowPath(p), nil, &wf)
		if err != nil {
			return provider.Status{}, err
		}
		st.Detail = append(st.Detail, fmt.Sprintf("%s: workflow %s is %s", name, p.Workflow, wf.State))
		if rem := hdr.Get("X-RateLimit-Remaining"); rem != "" {
			st.Detail = append(st.Detail, fmt.Sprintf("rate limit: %s of %s left, resets at unix %s", rem, hdr.Get("X-RateLimit-Limit"), hdr.Get("X-RateLimit-Reset")))
		}
	}
	return st, nil
}

// Dispatch asks for a run with return_run_details. A 200 carries the run ID; a
// 204 (a server without the parameter) or any other success without a run ID is
// ambiguous, so the hub reconciles by run name.
func (a *Adapter) Dispatch(ctx context.Context, req provider.DispatchRequest) (provider.Handle, error) {
	p, err := a.project(req.Project)
	if err != nil {
		return provider.Handle{}, err
	}
	label := a.entry.Runners[req.Platform.OS+"/"+req.Platform.Arch]
	if label == "" {
		return provider.Handle{}, invalid("no runner label configured for %s/%s", req.Platform.OS, req.Platform.Arch)
	}
	inputs := stubs.GitHubInputs{Attempt: req.AttemptID, Job: req.Job.Name, SHA: req.Commit, RunsOn: label,
		TimeoutMin: max(1, int((req.Timeout+time.Minute-1)/time.Minute))}
	body := map[string]any{"ref": p.DefaultBranch, "inputs": inputs.Map(), "return_run_details": true}
	var out struct {
		RunID   int64  `json:"workflow_run_id"`
		HTMLURL string `json:"html_url"`
	}
	status, _, err := a.call(ctx, http.MethodPost, workflowPath(p)+"/dispatches", body, &out)
	if err != nil {
		return provider.Handle{}, err // a 4xx is Definite, a 5xx or transport failure is not
	}
	if status != http.StatusOK || out.RunID == 0 {
		return provider.Handle{}, &provider.Error{Class: provider.ClassTransient,
			Err: fmt.Errorf("dispatch accepted (HTTP %d) without a run id; the run is found by its name", status)}
	}
	return newHandle(p, out.RunID, out.HTMLURL, req.AttemptID), nil
}

// Reconcile lists the workflow's recent dispatched runs and returns those whose
// run name is this attempt's. It never creates a run.
func (a *Adapter) Reconcile(ctx context.Context, req provider.DispatchRequest) ([]provider.Handle, error) {
	p, err := a.project(req.Project)
	if err != nil {
		return nil, err
	}
	q := url.Values{"event": {"workflow_dispatch"}, "per_page": {strconv.Itoa(perPage)},
		"created": {">=" + req.CreatedAt.Add(-reconcileSlack).UTC().Format(time.RFC3339)}}
	var found []provider.Handle
	for page := 1; ; page++ {
		q.Set("page", strconv.Itoa(page))
		var list struct {
			Runs []runJSON `json:"workflow_runs"`
		}
		if _, _, err := a.call(ctx, http.MethodGet, workflowPath(p)+"/runs?"+q.Encode(), nil, &list); err != nil {
			return nil, err
		}
		for _, r := range list.Runs {
			if attempt, ok := stubs.ParseRunName(r.DisplayTitle); ok && attempt == req.AttemptID {
				found = append(found, newHandle(p, r.ID, r.HTMLURL, attempt))
			}
		}
		if len(list.Runs) < perPage {
			return found, nil
		}
		if page == maxPages {
			if len(found) == 0 { // an empty answer means "not created": never claim it on a truncated list
				return nil, &provider.Error{Class: provider.ClassTransient, Err: errors.New("reconcile: run list truncated before the attempt's run was seen")}
			}
			return found, nil
		}
	}
}

// Cancel asks GitHub to cancel the run. A 409 (the run already finished) is not
// an error: the hub keeps polling to the terminal state either way.
func (a *Adapter) Cancel(ctx context.Context, h provider.Handle) error {
	d, err := parseHandle(h)
	if err != nil {
		return err
	}
	_, _, err = a.call(ctx, http.MethodPost, runPath(d)+"/cancel", nil, nil)
	if se := statusOf(err); se != nil && se.Status == http.StatusConflict {
		return nil
	}
	return err
}

// project returns the configured project of a request.
func (a *Adapter) project(name string) (config.ProviderProject, error) {
	p, ok := a.entry.Projects[name]
	if !ok {
		return p, invalid("project %q is not configured for provider %s", name, a.entry.ID)
	}
	return p, nil
}

// call is one API request: in is the JSON body (nil sends none), out receives a
// 2xx JSON body (nil skips it).
func (a *Adapter) call(ctx context.Context, method, path string, in, out any) (int, http.Header, error) {
	req, err := a.newReq(ctx, method, path, in)
	if err != nil {
		return 0, nil, err
	}
	return a.api.DoJSON(req, out)
}

func (a *Adapter) newReq(ctx context.Context, method, path string, in any) (*http.Request, error) {
	req, err := a.api.NewJSONRequest(ctx, method, path, in)
	if err != nil {
		return nil, &provider.Error{Class: provider.ClassInvalid, Definite: true, Err: err}
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", apiVersion)
	return req, nil
}

func workflowPath(p config.ProviderProject) string {
	return "repos/" + p.Repo + "/actions/workflows/" + url.PathEscape(p.Workflow)
}

func runPath(d data) string { return fmt.Sprintf("repos/%s/actions/runs/%d", d.Repo, d.RunID) }

func newHandle(p config.ProviderProject, id int64, htmlURL, attempt string) provider.Handle {
	raw, _ := json.Marshal(data{Repo: p.Repo, Workflow: p.Workflow, RunID: id, Attempt: attempt})
	return provider.Handle{ExternalID: strconv.FormatInt(id, 10), URL: htmlURL, Data: raw}
}

func invalid(format string, args ...any) *provider.Error {
	return &provider.Error{Class: provider.ClassInvalid, Definite: true, Err: fmt.Errorf(format, args...)}
}

func statusOf(err error) *provider.StatusError {
	var se *provider.StatusError
	if errors.As(err, &se) {
		return se
	}
	return nil
}
