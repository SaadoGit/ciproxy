// Package ghstatus posts GitHub commit statuses for legs run by any provider
// (DESIGN §7.2). It holds the client and the pure mapping from a leg or a group
// to a status; the outbox that calls it belongs to the hub.
package ghstatus

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"github.com/SaadoGit/ciproxy/internal/provider"
)

// DefaultBaseURL is the GitHub REST API origin.
const DefaultBaseURL = "https://api.github.com"

// maxDescription is a conservative cap: the REST docs state no limit on a
// description, so a longer one is cut rather than risk a rejected post.
const maxDescription = 140

// State is a GitHub commit status state.
type State string

// The states of POST /repos/{o}/{r}/statuses/{sha}.
const (
	Success State = "success"
	Failure State = "failure"
	Error   State = "error"
	Pending State = "pending"
)

// Status is one commit status to post.
type Status struct {
	Context     string
	State       State
	Description string
}

// Leg states of DESIGN §4.2 that are not yet terminal.
func pending(leg string) bool {
	switch leg {
	case "created", "blocked", "queued", "assigned", "running":
		return true
	}
	return false
}

// StateOf maps a leg state to a status state. Only passed is success; failed is
// failure; errored, canceled, skipped and any state this package does not know
// are error, so nothing but a pass can turn a commit green.
func StateOf(leg string) State {
	switch {
	case leg == "passed":
		return Success
	case leg == "failed":
		return Failure
	case pending(leg):
		return Pending
	}
	return Error
}

// ForLeg is the status of one job's leg: context ciproxy/<job>.
func ForLeg(job, leg string) Status {
	return Status{Context: "ciproxy/" + job, State: StateOf(leg), Description: leg}
}

// ForGroup is the status of a group target: context ciproxy/<target>. It is
// pending while any leg is, else failure if any failed, else error unless every
// leg passed.
func ForGroup(target string, legs []string) Status {
	var passed int
	var anyPending, anyFailed, anyOther bool
	for _, l := range legs {
		switch StateOf(l) {
		case Success:
			passed++
		case Pending:
			anyPending = true
		case Failure:
			anyFailed = true
		default:
			anyOther = true
		}
	}
	st := Status{Context: "ciproxy/" + target, Description: fmt.Sprintf("%d of %d jobs passed", passed, len(legs))}
	switch {
	case len(legs) == 0, !anyPending && !anyFailed && anyOther:
		st.State = Error
	case anyPending:
		st.State = Pending
	case anyFailed:
		st.State = Failure
	default:
		st.State = Success
	}
	return st
}

// Client posts statuses with one token to one API origin.
type Client struct{ api *provider.HTTPClient }

// New returns a client for the API at baseURL (empty is DefaultBaseURL). The
// token is sent only to that origin (I8).
func New(baseURL, token string) (*Client, error) {
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	api, err := provider.NewHTTPClient(baseURL, func(h http.Header) error {
		h.Set("Authorization", "Bearer "+token)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("ghstatus: %w", err)
	}
	return &Client{api: api}, nil
}

var shaRE = regexp.MustCompile(`^[0-9a-fA-F]{7,64}$`)

// Post creates a commit status on repo (owner/name) at sha. A 422 means GitHub
// does not have the commit; the status is skipped and Post returns nil.
func (c *Client) Post(ctx context.Context, repo, sha, statusContext string, state State, targetURL, description string) error {
	if strings.Count(repo, "/") != 1 || !shaRE.MatchString(sha) {
		return fmt.Errorf("ghstatus: want repo owner/name and a commit SHA, got %q and %q", repo, sha)
	}
	switch state {
	case Success, Failure, Error, Pending:
	default:
		return fmt.Errorf("ghstatus: unknown state %q", state)
	}
	if r := []rune(description); len(r) > maxDescription {
		description = string(r[:maxDescription-1]) + "…"
	}
	body := struct {
		State       State  `json:"state"`
		Context     string `json:"context"`
		Description string `json:"description,omitempty"`
		TargetURL   string `json:"target_url,omitempty"`
	}{state, statusContext, description, targetURL}
	req, err := c.api.NewJSONRequest(ctx, http.MethodPost, "repos/"+repo+"/statuses/"+sha, body)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	_, _, err = c.api.DoJSON(req, nil)
	var se *provider.StatusError
	if errors.As(err, &se) && se.Status == http.StatusUnprocessableEntity {
		return nil
	}
	return err
}
