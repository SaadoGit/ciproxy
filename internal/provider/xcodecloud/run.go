package xcodecloud

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/ciproxy/ciproxy/internal/fsstore"
	"github.com/ciproxy/ciproxy/internal/provider"
)

// handleData is all the adapter persists in Handle.Data.
type handleData struct {
	RunID      string `json:"run_id"`
	WorkflowID string `json:"workflow_id"`
}

func newHandle(runID, workflowID string) provider.Handle {
	data, _ := json.Marshal(handleData{RunID: runID, WorkflowID: workflowID})
	return provider.Handle{ExternalID: runID, Data: data}
}

// Dispatch waits until App Store Connect has indexed the owned branch, then
// starts the mapped workflow on it. Every failure before the POST is Definite:
// nothing was created.
func (a *Adapter) Dispatch(ctx context.Context, req provider.DispatchRequest) (provider.Handle, error) {
	wf, err := a.workflowOf(req)
	if err != nil {
		return provider.Handle{}, err
	}
	if req.Ref == "" {
		return provider.Handle{}, invalid("xcode-cloud builds a hub-owned branch and the request has none")
	}
	var repo struct {
		Data resource `json:"data"`
	}
	if err := a.get(ctx, "/v1/ciWorkflows/"+url.PathEscape(wf)+"/repository", &repo); err != nil {
		return provider.Handle{}, definite(err)
	}
	refID, err := a.waitRef(ctx, repo.Data.ID, branchName(req.Ref))
	if err != nil {
		return provider.Handle{}, err
	}
	type rel struct {
		Data map[string]string `json:"data"`
	}
	body := map[string]any{"data": map[string]any{
		"type":       "ciBuildRuns",
		"attributes": map[string]any{"clean": false},
		"relationships": map[string]rel{
			"workflow":          {map[string]string{"type": "ciWorkflows", "id": wf}},
			"sourceBranchOrTag": {map[string]string{"type": "scmGitReferences", "id": refID}},
		},
	}}
	var out struct {
		Data resource `json:"data"`
	}
	if err := a.send(ctx, "POST", "/v1/ciBuildRuns", body, &out); err != nil {
		return provider.Handle{}, err // httpx classes it: a 4xx is Definite, a timeout is not
	}
	if out.Data.ID == "" {
		return provider.Handle{}, &provider.Error{Class: provider.ClassTransient, Err: errors.New("build run created without an id")}
	}
	return newHandle(out.Data.ID, wf), nil
}

// waitRef polls the repository's git references until the branch is listed,
// for at most ref_sync_timeout (A3: indexing time is proven only by a live smoke).
func (a *Adapter) waitRef(ctx context.Context, repoID, name string) (string, error) {
	deadline := a.now().Add(a.refSync)
	for {
		var id string
		err := a.pages(ctx, "/v1/scmRepositories/"+url.PathEscape(repoID)+"/gitReferences?limit=200", func(l *list) bool {
			for _, r := range l.Data {
				if r.Attributes.Name == name && !r.Attributes.IsDeleted && r.Attributes.Kind != "TAG" {
					id = r.ID
					return true
				}
			}
			return false
		})
		if err != nil {
			return "", definite(err)
		}
		if id != "" {
			return id, nil
		}
		if !a.now().Before(deadline) {
			return "", &provider.Error{Class: provider.ClassTransient, Definite: true,
				Err: fmt.Errorf("branch %q is not indexed by App Store Connect after %s", name, a.refSync)}
		}
		if err := a.sleep(ctx, refPollEvery); err != nil {
			return "", err
		}
	}
}

// reconcileWindow is how far before CreatedAt a build may appear to have been
// created, for clock skew between the hub and Apple. The owned ref is unique
// to the attempt, so a wider window cannot admit a foreign build.
const (
	reconcileWindow = 2 * time.Minute
	reconcileLimit  = 100
)

// Reconcile lists the workflow's newest builds with their source reference
// included and keeps those built from the owned ref since CreatedAt. The list
// endpoint has no filter for either, so a page entirely inside the window
// cannot be searched to its end: that is ErrUnsupported and the attempt
// becomes unknown (A6).
func (a *Adapter) Reconcile(ctx context.Context, req provider.DispatchRequest) ([]provider.Handle, error) {
	wf, err := a.workflowOf(req)
	if err != nil {
		return nil, err
	}
	var l list
	q := url.Values{"include": {"sourceBranchOrTag"}, "sort": {"-number"}, "limit": {fmt.Sprint(reconcileLimit)}}
	if err := a.get(ctx, "/v1/ciWorkflows/"+url.PathEscape(wf)+"/buildRuns?"+q.Encode(), &l); err != nil {
		return nil, err
	}
	refName := map[string]string{}
	for _, r := range l.Included {
		refName[r.ID] = r.Attributes.Name
	}
	since := req.CreatedAt.Add(-reconcileWindow)
	var found []provider.Handle
	for _, r := range l.Data {
		if r.Attributes.CreatedDate.Before(since) {
			return found, nil
		}
		if src := r.Relationships.SourceBranchOrTag.Data; src != nil && refName[src.ID] == branchName(req.Ref) {
			found = append(found, newHandle(r.ID, wf))
		}
	}
	if len(l.Data) >= reconcileLimit {
		return nil, provider.ErrUnsupported
	}
	return found, nil
}

// Poll maps executionProgress and completionStatus to a phase. Once the build
// is terminal it adds the billed minutes, the sum of its actions' durations.
func (a *Adapter) Poll(ctx context.Context, h provider.Handle) (provider.Progress, error) {
	var out struct {
		Data resource `json:"data"`
	}
	if err := a.get(ctx, "/v1/ciBuildRuns/"+url.PathEscape(h.ExternalID), &out); err != nil {
		return provider.Progress{}, handleErr(err)
	}
	at := out.Data.Attributes
	p := provider.Progress{StartedAt: at.StartedDate, FinishedAt: at.FinishedDate}
	if at.SourceCommit != nil {
		p.ObservedCommit = at.SourceCommit.CommitSha // empty while pending; the hub's mismatch rule handles that
	}
	switch at.ExecutionProgress {
	case "PENDING":
		p.Phase = provider.PhaseQueued
	case "RUNNING":
		p.Phase = provider.PhaseRunning
	case "COMPLETE":
		switch at.CompletionStatus {
		case "SUCCEEDED":
			p.Phase = provider.PhasePassed
		case "FAILED":
			one := 1
			p.Phase, p.ExitCode = provider.PhaseFailed, &one
		case "ERRORED", "SKIPPED":
			p.Phase, p.Detail = provider.PhaseInfraError, strings.ToLower(at.CompletionStatus)
		case "CANCELED":
			p.Phase, p.Detail = provider.PhaseCanceled, at.CancelReason
		default:
			return provider.Progress{}, &provider.Error{Class: provider.ClassTransient, Err: fmt.Errorf("unknown completionStatus %q", at.CompletionStatus)}
		}
	default:
		return provider.Progress{}, &provider.Error{Class: provider.ClassTransient, Err: fmt.Errorf("unknown executionProgress %q", at.ExecutionProgress)}
	}
	if at.ExecutionProgress != "COMPLETE" {
		return p, nil
	}
	if p.FinishedAt.IsZero() { // a build skipped before it started: keep Poll idempotent
		p.FinishedAt = at.CreatedDate
		if p.FinishedAt.IsZero() {
			p.FinishedAt = a.now()
		}
	}
	actions, err := a.all(ctx, "/v1/ciBuildRuns/"+url.PathEscape(h.ExternalID)+"/actions?limit=200")
	if err != nil {
		return provider.Progress{}, handleErr(err)
	}
	var minutes float64
	for _, act := range actions {
		if s, f := act.Attributes.StartedDate, act.Attributes.FinishedDate; !s.IsZero() && f.After(s) {
			minutes += f.Sub(s).Minutes()
		}
	}
	p.BilledMinutes = &minutes
	return p, nil
}

// Cancel: App Store Connect has no public route to stop a build. The hub keeps
// polling and the minutes are billed.
func (a *Adapter) Cancel(context.Context, provider.Handle) error { return provider.ErrUnsupported }

// StreamLogs writes each build action and its issues as text. Xcode Cloud's own
// log bundle is an artifact; the issues are what the API exposes as text.
func (a *Adapter) StreamLogs(ctx context.Context, h provider.Handle, w io.Writer) error {
	actions, err := a.all(ctx, "/v1/ciBuildRuns/"+url.PathEscape(h.ExternalID)+"/actions?limit=200")
	if err != nil {
		return handleErr(err)
	}
	var buf bytes.Buffer // written only when complete, so a retry never duplicates a half log
	for _, act := range actions {
		at := act.Attributes
		fmt.Fprintf(&buf, "== %s (%s): %s %s\n", at.Name, at.ActionType, at.ExecutionProgress, at.CompletionStatus)
		issues, err := a.all(ctx, "/v1/ciBuildActions/"+url.PathEscape(act.ID)+"/issues?limit=200")
		if err != nil {
			return handleErr(err)
		}
		for _, is := range issues {
			loc := ""
			if fs := is.Attributes.FileSource; fs != nil {
				loc = fmt.Sprintf("%s:%d: ", fs.Path, fs.LineNumber)
			}
			fmt.Fprintf(&buf, "%s: %s%s\n", is.Attributes.IssueType, loc, is.Attributes.Message)
		}
	}
	_, err = w.Write(buf.Bytes())
	return err
}

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

func safeName(s string) string {
	s = strings.Trim(unsafeName.ReplaceAllString(s, "_"), "._")
	if s == "" {
		return "artifact"
	}
	return s
}

// FetchArtifacts downloads every artifact of every build action, credential-free
// (the signed URL is the authority), and extracts each zip under
// dir/<action>/<archive>/ with the §5.6 rules. A failure removes what this call
// wrote, so a retry on the same directory starts clean.
func (a *Adapter) FetchArtifacts(ctx context.Context, h provider.Handle, dir string) (arts []provider.Artifact, err error) {
	actions, err := a.all(ctx, "/v1/ciBuildRuns/"+url.PathEscape(h.ExternalID)+"/actions?limit=200")
	if err != nil {
		return nil, handleErr(err)
	}
	var written []string
	defer func() {
		if err != nil {
			for _, d := range written {
				os.RemoveAll(filepath.Join(dir, filepath.FromSlash(d)))
				os.Remove(filepath.Join(dir, filepath.FromSlash(path.Dir(d)))) // the action's directory, if now empty
			}
			arts = nil
		}
	}()
	files, total := 0, int64(0)
	for _, act := range actions {
		found, err := a.all(ctx, "/v1/ciBuildActions/"+url.PathEscape(act.ID)+"/artifacts?limit=200")
		if err != nil {
			return nil, handleErr(err)
		}
		for _, art := range found {
			sub := path.Join(safeName(act.Attributes.Name), safeName(strings.TrimSuffix(art.Attributes.FileName, ".zip")))
			for n := 2; slices.Contains(written, sub); n++ {
				sub = fmt.Sprintf("%s-%d", sub, n)
			}
			written = append(written, sub)
			got, err := a.extract(ctx, art.Attributes.DownloadURL, filepath.Join(dir, filepath.FromSlash(sub)), fsstore.DefaultArtifactMaxFiles-files, fsstore.DefaultArtifactMaxBytes-total)
			if err != nil {
				return nil, err
			}
			for _, f := range got {
				arts = append(arts, provider.Artifact{Name: sub + "/" + f.Name, Size: f.Size})
				files++
				total += f.Size
			}
		}
	}
	return arts, nil
}

// extract downloads one signed URL to a temporary file and unpacks the zip into dir.
func (a *Adapter) extract(ctx context.Context, signedURL, dir string, maxFiles int, maxBytes int64) ([]provider.Artifact, error) {
	resp, err := a.http.Download(ctx, signedURL)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	tmp, err := os.CreateTemp("", "xcodecloud-artifact-*.zip")
	if err != nil {
		return nil, err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	n, err := io.Copy(tmp, io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, &provider.Error{Class: provider.ClassTransient, Err: errors.New("artifact download interrupted")}
	}
	if n > maxBytes {
		return nil, fsstore.ErrTooLarge
	}
	zr, err := zip.NewReader(tmp, n)
	if err != nil {
		return nil, &provider.Error{Class: provider.ClassInvalid, Err: errors.New("artifact is not a zip archive")}
	}
	if _, err := fsstore.ExtractZipDir(dir, zr, maxFiles, maxBytes); err != nil {
		return nil, err
	}
	var out []provider.Artifact
	for _, f := range zr.File {
		name := strings.ReplaceAll(f.Name, "\\", "/")
		if !strings.HasSuffix(name, "/") {
			out = append(out, provider.Artifact{Name: name, Size: int64(f.UncompressedSize64)})
		}
	}
	return out, nil
}
