// Package xcodecloud is the Xcode Cloud adapter (DESIGN §7.3). It is a mapped
// provider: it starts an existing App Store Connect workflow for a
// "project/job" key on a hub-owned branch, so a green certifies that workflow
// and not the manifest job unless the mapping says equivalent. There is no
// result file and no public cancel route.
package xcodecloud

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/SaadoGit/ciproxy/internal/config"
	"github.com/SaadoGit/ciproxy/internal/provider"
)

const (
	defaultBaseURL = "https://api.appstoreconnect.apple.com"
	refPollEvery   = 5 * time.Second
	maxPages       = 25 // a runaway links.next chain ends as an error, not a loop
)

// Options are what the registry and the tests supply beyond the config entry.
type Options struct {
	BaseURL string                                     // default https://api.appstoreconnect.apple.com
	Resolve func(ref string) (string, error)           // config.Config.Resolve
	Clock   func() time.Time                           // nil = time.Now
	Sleep   func(context.Context, time.Duration) error // waits between ref-index polls; nil = a real timer
}

// Adapter is the Xcode Cloud provider. Besides its configuration it holds the
// cached JWT and nothing else; a build is found again from Handle.Data.
type Adapter struct {
	info      provider.Info
	workflows map[string]config.XcodeCloudFlow // "project/job" -> workflow
	refSync   time.Duration
	http      *provider.HTTPClient
	now       func() time.Time
	sleep     func(context.Context, time.Duration) error

	keyID, issuer string
	key           *ecdsa.PrivateKey
	mu            sync.Mutex // guards the token cache; calls come from several attempt goroutines
	token         string
	mintedAt      time.Time
}

var _ provider.Provider = (*Adapter)(nil)

// New builds the adapter from its config entry, resolving the key id, issuer
// id and private key references.
func New(entry config.Provider, opts Options) (*Adapter, error) {
	if opts.Resolve == nil {
		return nil, errors.New("xcodecloud: Options.Resolve is required")
	}
	a := &Adapter{
		info: provider.Info{ID: entry.ID, Type: config.TypeXcodeCloud, Priority: entry.Priority, Trust: provider.TrustHostedCI,
			Ref: provider.RefOwnedTip, Logs: provider.LogAfter, ResultFile: false},
		workflows: entry.Workflows,
		refSync:   entry.RefSyncTimeout.Std(),
		now:       opts.Clock,
		sleep:     opts.Sleep,
	}
	if a.refSync <= 0 {
		a.refSync = 3 * time.Minute
	}
	if a.now == nil {
		a.now = time.Now
	}
	if a.sleep == nil {
		a.sleep = func(ctx context.Context, d time.Duration) error {
			t := time.NewTimer(d)
			defer t.Stop()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-t.C:
				return nil
			}
		}
	}
	var pemText string
	for _, f := range []struct {
		name, ref string
		dst       *string
	}{{"key_id", entry.KeyID, &a.keyID}, {"issuer_id", entry.IssuerID, &a.issuer}, {"private_key", entry.PrivateKey, &pemText}} {
		v, err := opts.Resolve(f.ref)
		if err != nil {
			return nil, fmt.Errorf("xcodecloud: providers[%s].%s: %w", entry.ID, f.name, err)
		}
		*f.dst = v
	}
	var err error
	if a.key, err = parseKey(pemText); err != nil {
		return nil, fmt.Errorf("xcodecloud: providers[%s].private_key: %w", entry.ID, err)
	}
	base := opts.BaseURL
	if base == "" {
		base = defaultBaseURL
	}
	if a.http, err = provider.NewHTTPClient(base, a.setCredential); err != nil {
		return nil, fmt.Errorf("xcodecloud: %w", err)
	}
	a.http.Now = a.now
	return a, nil
}

// Info returns the static description.
func (a *Adapter) Info() provider.Info { return a.info }

// Probe lists the account's products and workflows into Status.Detail, which
// is how an operator finds the IDs for `workflows:`. Jobs are the configured
// keys: a mapped provider serves only those.
func (a *Adapter) Probe(ctx context.Context) (provider.Status, error) {
	st := provider.Status{Platforms: []provider.Platform{{OS: "macos", Arch: "arm64"}}, Jobs: []string{}}
	keyOf := map[string]string{}
	for key, f := range a.workflows {
		st.Jobs = append(st.Jobs, key)
		keyOf[f.ID] = key
	}
	slices.Sort(st.Jobs)
	products, err := a.all(ctx, "/v1/ciProducts?limit=200")
	if err != nil {
		return provider.Status{}, err
	}
	for _, p := range products {
		st.Detail = append(st.Detail, fmt.Sprintf("product %q id=%s", p.Attributes.Name, p.ID))
		flows, err := a.all(ctx, "/v1/ciProducts/"+url.PathEscape(p.ID)+"/workflows?limit=200")
		if err != nil {
			return provider.Status{}, err
		}
		for _, w := range flows {
			line := fmt.Sprintf("  workflow %q id=%s enabled=%t", w.Attributes.Name, w.ID, w.Attributes.IsEnabled)
			if key, ok := keyOf[w.ID]; ok {
				line += " mapped as " + key
			}
			st.Detail = append(st.Detail, line)
		}
	}
	return st, nil
}

// resource is the one JSON:API shape every call decodes into: the union of
// the attributes the adapter reads. Absent and null fields stay zero.
type resource struct {
	ID         string `json:"id"`
	Attributes struct {
		Name              string    `json:"name"`
		IsEnabled         bool      `json:"isEnabled"`
		CanonicalName     string    `json:"canonicalName"`
		IsDeleted         bool      `json:"isDeleted"`
		Kind              string    `json:"kind"`
		CreatedDate       time.Time `json:"createdDate"`
		StartedDate       time.Time `json:"startedDate"`
		FinishedDate      time.Time `json:"finishedDate"`
		ExecutionProgress string    `json:"executionProgress"`
		CompletionStatus  string    `json:"completionStatus"`
		CancelReason      string    `json:"cancelReason"`
		SourceCommit      *struct {
			CommitSha string `json:"commitSha"`
		} `json:"sourceCommit"`
		ActionType string `json:"actionType"`
		IssueType  string `json:"issueType"`
		Message    string `json:"message"`
		FileSource *struct {
			Path       string `json:"path"`
			LineNumber int    `json:"lineNumber"`
		} `json:"fileSource"`
		FileName    string `json:"fileName"`
		DownloadURL string `json:"downloadUrl"`
	} `json:"attributes"`
	Relationships struct {
		SourceBranchOrTag struct {
			Data *struct {
				ID string `json:"id"`
			} `json:"data"`
		} `json:"sourceBranchOrTag"`
	} `json:"relationships"`
}

type list struct {
	Data     []resource `json:"data"`
	Included []resource `json:"included"`
	Links    struct {
		Next string `json:"next"`
	} `json:"links"`
}

// get decodes one GET into out.
func (a *Adapter) get(ctx context.Context, ref string, out any) error {
	return a.send(ctx, "GET", ref, nil, out)
}

func (a *Adapter) send(ctx context.Context, method, ref string, in, out any) error {
	req, err := a.http.NewJSONRequest(ctx, method, ref, in)
	if err != nil {
		return &provider.Error{Class: provider.ClassInvalid, Definite: true, Err: err}
	}
	_, _, err = a.http.DoJSON(req, out)
	return err
}

// pages follows links.next from ref until visit reports done or the pages end.
func (a *Adapter) pages(ctx context.Context, ref string, visit func(*list) (done bool)) error {
	for range maxPages {
		var l list
		if err := a.get(ctx, ref, &l); err != nil {
			return err
		}
		if visit(&l) || l.Links.Next == "" {
			return nil
		}
		ref = l.Links.Next
	}
	return &provider.Error{Class: provider.ClassTransient, Err: fmt.Errorf("more than %d pages", maxPages)}
}

// all returns every resource of a list endpoint.
func (a *Adapter) all(ctx context.Context, ref string) ([]resource, error) {
	var out []resource
	err := a.pages(ctx, ref, func(l *list) bool { out = append(out, l.Data...); return false })
	return out, err
}

// handleErr marks a 404 on a persisted handle as the vendor having no such build.
func handleErr(err error) error {
	var se *provider.StatusError
	if errors.As(err, &se) && se.Status == 404 {
		return fmt.Errorf("%w: %w", provider.ErrNotFound, err)
	}
	return err
}

// definite marks a failure of a step that runs before anything is created.
func definite(err error) error {
	var pe *provider.Error
	if errors.As(err, &pe) && !pe.Definite {
		c := *pe
		c.Definite = true
		return &c
	}
	return err
}

func invalid(format string, args ...any) error {
	return &provider.Error{Class: provider.ClassInvalid, Definite: true, Err: fmt.Errorf(format, args...)}
}

// workflowOf is the mapped workflow of the request's "project/job".
func (a *Adapter) workflowOf(req provider.DispatchRequest) (string, error) {
	key := req.Project + "/" + req.Job.Name
	f, ok := a.workflows[key]
	if !ok || f.ID == "" {
		return "", invalid("no workflow mapped for %q", key)
	}
	return f.ID, nil
}

// branchName is the owned ref as App Store Connect names a branch.
func branchName(ref string) string { return strings.TrimPrefix(ref, "refs/heads/") }
