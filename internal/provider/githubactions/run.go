package githubactions

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/ciproxy/ciproxy/internal/fsstore"
	"github.com/ciproxy/ciproxy/internal/provider"
	"github.com/ciproxy/ciproxy/internal/quota"
	"github.com/ciproxy/ciproxy/internal/stubs"
)

// runJSON is the part of a workflow run the adapter reads.
type runJSON struct {
	ID           int64     `json:"id"`
	DisplayTitle string    `json:"display_title"`
	Status       string    `json:"status"`
	Conclusion   string    `json:"conclusion"`
	HTMLURL      string    `json:"html_url"`
	CreatedAt    time.Time `json:"created_at"`
	RunStartedAt time.Time `json:"run_started_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

type jobJSON struct {
	ID          int64     `json:"id"`
	Name        string    `json:"name"`
	Conclusion  string    `json:"conclusion"`
	StartedAt   time.Time `json:"started_at"`
	CompletedAt time.Time `json:"completed_at"`
	Labels      []string  `json:"labels"`
}

func parseHandle(h provider.Handle) (data, error) {
	var d data
	if err := json.Unmarshal(h.Data, &d); err != nil || d.Repo == "" || d.RunID <= 0 {
		return d, invalid("handle %q carries no github-actions run", h.ExternalID)
	}
	return d, nil
}

// Poll reports the run's phase. It sends If-None-Match with the ETag of the last
// answer (a 304 does not count against the primary rate limit) and reuses that
// answer on a 304.
func (a *Adapter) Poll(ctx context.Context, h provider.Handle) (provider.Progress, error) {
	d, err := parseHandle(h)
	if err != nil {
		return provider.Progress{}, err
	}
	req, err := a.newReq(ctx, http.MethodGet, runPath(d), nil)
	if err != nil {
		return provider.Progress{}, err
	}
	last, haveLast := a.cached(h.ExternalID)
	if haveLast {
		req.Header.Set("If-None-Match", last.etag)
	}
	var run runJSON
	status, hdr, err := a.api.DoJSON(req, &run)
	if err != nil {
		if se := statusOf(err); se != nil && se.Status == http.StatusNotFound {
			return provider.Progress{}, fmt.Errorf("%w: %w", provider.ErrNotFound, err)
		}
		return provider.Progress{}, err
	}
	if status == http.StatusNotModified {
		if !haveLast {
			return provider.Progress{}, &provider.Error{Class: provider.ClassTransient, Err: errors.New("304 without a cached answer")}
		}
		return last.prog, nil
	}
	pr, err := a.progress(ctx, d, run)
	if err != nil {
		return provider.Progress{}, err
	}
	if etag := hdr.Get("ETag"); etag != "" {
		a.store(h.ExternalID, cachedPoll{etag: etag, prog: pr})
	}
	return pr, nil
}

func (a *Adapter) cached(id string) (cachedPoll, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	c, ok := a.cache[id]
	return c, ok
}

func (a *Adapter) store(id string, c cachedPoll) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.cache) >= etagCacheMax {
		clear(a.cache) // safe to lose: the next Poll sends no ETag
	}
	a.cache[id] = c
}

// progress maps a run to a Progress. ObservedCommit stays empty on purpose: the
// run's head_sha is the stub's own commit on the default branch, not the one
// under test; the result file (§3.2) is the proof of what was built.
func (a *Adapter) progress(ctx context.Context, d data, run runJSON) (provider.Progress, error) {
	pr := provider.Progress{StartedAt: run.RunStartedAt}
	if pr.StartedAt.IsZero() {
		pr.StartedAt = run.CreatedAt
	}
	switch run.Status {
	case "completed":
		pr.FinishedAt = run.UpdatedAt
		switch run.Conclusion {
		case "success":
			pr.Phase = provider.PhasePassed
		case "failure":
			pr.Phase = provider.PhaseFailed
		case "timed_out":
			pr.Phase, pr.Detail = provider.PhaseFailed, "timeout"
		case "cancelled":
			pr.Phase = provider.PhaseCanceled
		case "startup_failure":
			return pr, invalid("workflow run %d could not start (startup_failure): check the stub workflow file", d.RunID)
		default: // skipped, neutral, stale, action_required: no verdict on the job
			pr.Phase, pr.Detail = provider.PhaseInfraError, "run concluded "+run.Conclusion
		}
		billed, err := a.billed(ctx, d)
		if err != nil {
			return pr, err
		}
		pr.BilledMinutes = &billed
	case "in_progress":
		pr.Phase = provider.PhaseRunning
	default: // queued, waiting, requested, pending
		pr.Phase = provider.PhaseQueued
	}
	return pr, nil
}

// billed is Σ over the run's jobs of ceil(job minutes) × the weight of the
// job's platform. GitHub rounds each job up to a whole minute; the multipliers
// are the operator's quota.weights (docs/providers/github-actions.md).
func (a *Adapter) billed(ctx context.Context, d data) (float64, error) {
	jobs, err := a.jobs(ctx, d)
	if err != nil {
		return 0, err
	}
	total := 0.0
	for _, j := range jobs {
		if !j.StartedAt.IsZero() && !j.CompletedAt.IsZero() {
			total += quota.Billed(j.CompletedAt.Sub(j.StartedAt), a.jobWeight(j.Labels))
		}
	}
	return total, nil
}

// jobWeight finds the platform of a job by the runner label it ran on. A job
// on a label no `runners` entry names weighs 1.
func (a *Adapter) jobWeight(labels []string) float64 {
	for _, l := range labels {
		if key, ok := a.labels[l]; ok {
			os, arch, _ := strings.Cut(key, "/")
			return quota.Weight(a.weights, os, arch)
		}
	}
	return 1
}

// jobs lists the latest execution's jobs.
func (a *Adapter) jobs(ctx context.Context, d data) ([]jobJSON, error) {
	var all []jobJSON
	for page := 1; page <= maxPages; page++ {
		var out struct {
			Jobs []jobJSON `json:"jobs"`
		}
		path := fmt.Sprintf("%s/jobs?filter=latest&per_page=%d&page=%d", runPath(d), perPage, page)
		if _, _, err := a.call(ctx, http.MethodGet, path, nil, &out); err != nil {
			return nil, err
		}
		all = append(all, out.Jobs...)
		if len(out.Jobs) < perPage {
			break
		}
	}
	return all, nil
}

// StreamLogs writes each job's log, one after another. A job's log route
// redirects to a blob store; the client follows it without the credential.
func (a *Adapter) StreamLogs(ctx context.Context, h provider.Handle, w io.Writer) error {
	d, err := parseHandle(h)
	if err != nil {
		return err
	}
	jobs, err := a.jobs(ctx, d)
	if err != nil {
		return err
	}
	for _, j := range jobs {
		if j.StartedAt.IsZero() || j.Conclusion == "skipped" {
			continue
		}
		resp, err := a.download(ctx, fmt.Sprintf("repos/%s/actions/jobs/%d/logs", d.Repo, j.ID))
		if err != nil {
			return err
		}
		_, werr := fmt.Fprintf(w, "=== job %s ===\n", j.Name)
		if werr == nil {
			_, werr = io.Copy(w, resp.Body)
		}
		resp.Body.Close()
		if werr != nil {
			return &provider.Error{Class: provider.ClassTransient, Err: fmt.Errorf("job %d log: %w", j.ID, werr)}
		}
	}
	return nil
}

// download GETs an API route that redirects to a signed blob and returns the blob's response.
func (a *Adapter) download(ctx context.Context, path string) (*http.Response, error) {
	req, err := a.newReq(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	return a.dl.Do(req)
}

// FetchArtifacts downloads the attempt's artifact zip and extracts it into dir
// (zip slip, links and bombs are refused by fsstore.ExtractZipDir). The result
// file ciproxy-result.json arrives with the rest.
func (a *Adapter) FetchArtifacts(ctx context.Context, h provider.Handle, dir string) ([]provider.Artifact, error) {
	d, err := parseHandle(h)
	if err != nil {
		return nil, err
	}
	name := stubs.ArtifactName(d.Attempt)
	var list struct {
		Artifacts []struct {
			ID      int64  `json:"id"`
			Name    string `json:"name"`
			Expired bool   `json:"expired"`
		} `json:"artifacts"`
	}
	path := fmt.Sprintf("%s/artifacts?name=%s&per_page=%d", runPath(d), url.QueryEscape(name), perPage)
	if _, _, err := a.call(ctx, http.MethodGet, path, nil, &list); err != nil {
		return nil, err
	}
	for _, art := range list.Artifacts {
		if art.Name == name && !art.Expired {
			return a.extract(ctx, fmt.Sprintf("repos/%s/actions/artifacts/%d/zip", d.Repo, art.ID), dir)
		}
	}
	return nil, fmt.Errorf("artifact %s of run %d: %w", name, d.RunID, provider.ErrNotFound)
}

// extract spools the zip to a temporary file (archive/zip needs random access)
// and unpacks it.
func (a *Adapter) extract(ctx context.Context, path, dir string) ([]provider.Artifact, error) {
	resp, err := a.download(ctx, path)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	f, err := os.CreateTemp("", "ciproxy-artifact-*.zip")
	if err != nil {
		return nil, err
	}
	defer func() { f.Close(); os.Remove(f.Name()) }()
	n, err := io.Copy(f, io.LimitReader(resp.Body, fsstore.DefaultArtifactMaxBytes+1))
	if err != nil {
		return nil, &provider.Error{Class: provider.ClassTransient, Err: fmt.Errorf("artifact download: %w", err)}
	}
	if n > fsstore.DefaultArtifactMaxBytes {
		return nil, invalid("artifact zip is larger than %d bytes", fsstore.DefaultArtifactMaxBytes)
	}
	zr, err := zip.NewReader(f, n)
	if err != nil {
		return nil, invalid("artifact is not a zip: %v", err)
	}
	if _, err := fsstore.ExtractZipDir(dir, zr, fsstore.DefaultArtifactMaxFiles, fsstore.DefaultArtifactMaxBytes); err != nil {
		return nil, err
	}
	var out []provider.Artifact
	err = fs.WalkDir(os.DirFS(dir), ".", func(p string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		fi, err := e.Info()
		if err == nil {
			out = append(out, provider.Artifact{Name: p, Size: fi.Size()})
		}
		return err
	})
	return out, err
}
