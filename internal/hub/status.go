package hub

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/SaadoGit/ciproxy/internal/ghstatus"
	"github.com/SaadoGit/ciproxy/internal/store"
)

// The commit-status outbox (§7.2). A leg of a reporting run whose wanted status
// differs from legs.status_reported is pending. The loop reads them, posts each
// with ghstatus outside any transaction, then records what it posted with a
// compare-and-set, so a status is posted at least once and a stale poster never
// overwrites a newer report. It runs off the scheduler goroutine (W5) and knows
// no provider type: the status provider is the one config names.

const (
	statusIdle     = time.Minute      // rescan without an event: a missed wake costs at most this
	statusBackoff  = 10 * time.Second // first retry of a run whose post failed; doubles
	statusBackoffM = 5 * time.Minute
)

// statusTarget is where one project's statuses go.
type statusTarget struct {
	client *ghstatus.Client
	repo   string // owner/name
}

// outbox is the loop's state. Nothing in it is needed for correctness: losing
// it (a restart) can repost a group status, never lose one.
type outbox struct {
	h       *Hub
	targets map[string]*statusTarget // by project; only successes are kept
	warned  map[string]bool          // projects reported without a status provider
	retry   map[string]cooldown      // by run: its last post failed
	groups  map[string]ghstatus.Status
}

type cooldown struct {
	until time.Time
	wait  time.Duration
}

func (h *Hub) statusLoop(ctx context.Context) {
	o := &outbox{h: h, targets: map[string]*statusTarget{}, warned: map[string]bool{},
		retry: map[string]cooldown{}, groups: map[string]ghstatus.Status{}}
	for {
		changed := h.changes() // taken before the scan: a commit during it wakes the next one
		wait := o.pass(ctx)
		select {
		case <-ctx.Done():
			return
		case <-changed:
		case <-h.clock.After(wait):
		}
	}
}

// pass posts what is pending and returns how long to wait without an event.
func (o *outbox) pass(ctx context.Context) time.Duration {
	h := o.h
	pending, err := h.db.PendingStatuses(ctx)
	if err != nil {
		if ctx.Err() == nil {
			h.logf("hub: status outbox: %v", err)
		}
		return statusBackoff
	}
	now := h.clock.Now()
	wait := statusIdle
	for i := 0; i < len(pending) && ctx.Err() == nil; {
		j := i
		for j < len(pending) && pending[j].Run.ID == pending[i].Run.ID {
			j++
		}
		run, legs := pending[i].Run, pending[i:j]
		i = j
		if c, ok := o.retry[run.ID]; ok && now.Before(c.until) {
			wait = min(wait, c.until.Sub(now))
			continue
		}
		if err := o.postRun(ctx, run, legs); err != nil {
			if ctx.Err() != nil {
				return wait
			}
			c := o.retry[run.ID]
			c.wait = min(max(2*c.wait, statusBackoff), statusBackoffM)
			c.until = now.Add(c.wait)
			o.retry[run.ID] = c
			wait = min(wait, c.wait)
			h.logf("hub: status outbox: run %s: %s (retry in %s)", run.ID, h.scrubText(err.Error()), c.wait)
			continue
		}
		delete(o.retry, run.ID)
	}
	return wait
}

// target resolves where a project's statuses go: its commit_status provider's
// token, and that provider's repository for the project.
func (o *outbox) target(project string) (*statusTarget, error) {
	if t := o.targets[project]; t != nil {
		return t, nil
	}
	h := o.h
	id := h.cfg.Projects[project].CommitStatus.Provider
	if id == "" {
		if !o.warned[project] {
			o.warned[project] = true
			h.logf("hub: status outbox: project %s asks for commit statuses but has no commit_status.provider", project)
		}
		return nil, nil
	}
	c := h.providerCfg(id)
	if c == nil || c.Projects[project].Repo == "" {
		return nil, fmt.Errorf("commit_status.provider %q has no repository for project %s", id, project)
	}
	token, err := h.cfg.Resolve(c.Token) // its error names the ref's source, never the value
	if err != nil {
		return nil, fmt.Errorf("providers[%s].token: %w", id, err)
	}
	client, err := ghstatus.New(h.statusAPI(), token)
	if err != nil {
		return nil, err
	}
	t := &statusTarget{client: client, repo: c.Projects[project].Repo}
	o.targets[project] = t
	return t, nil
}

// postRun posts one run's pending legs, and its group status when its target
// is a group. The group goes first and the legs are marked one by one, so a
// crash between two steps reposts (at least once) and never loses a status.
func (o *outbox) postRun(ctx context.Context, run store.Run, legs []store.PendingStatus) error {
	t, err := o.target(run.Project)
	if err != nil || t == nil {
		return err
	}
	d, err := o.h.db.GetRun(ctx, run.ID)
	if err != nil {
		return err
	}
	g, isGroup := groupStatus(run.Target, d.Legs)
	if isGroup && o.groups[run.ID] != g {
		if err := t.client.Post(ctx, t.repo, run.CommitSHA, g.Context, g.State, "", g.Description); err != nil {
			return err
		}
		o.groups[run.ID] = g
	}
	for _, p := range legs {
		st := ghstatus.ForLeg(p.Leg.Job, string(p.Leg.State))
		// p.Status is what the store counts as pending; it is the state posted
		// and the one recorded, so a leg can never stay pending after its post.
		if err := t.client.Post(ctx, t.repo, run.CommitSHA, st.Context, ghstatus.State(p.Status), "", st.Description); err != nil {
			return err
		}
		switch err := o.h.db.MarkStatusReported(ctx, p.Leg.ID, store.CommitStatus(p.Leg.StatusReported), p.Status); {
		case errors.Is(err, store.ErrStale): // another poster won: nothing to do
		case err != nil:
			return err
		}
	}
	if isGroup && g.State != ghstatus.Pending {
		delete(o.groups, run.ID) // terminal and every leg recorded: nothing changes after it
	}
	return nil
}

// groupStatus is the status of a run whose target is a group: a target no leg
// is named after. The legs are the whole closure, so a dependency counts too.
func groupStatus(target string, legs []store.Leg) (ghstatus.Status, bool) {
	states := make([]string, len(legs))
	for i, l := range legs {
		if l.Job == target {
			return ghstatus.Status{}, false
		}
		states[i] = string(l.State)
	}
	return ghstatus.ForGroup(target, states), true
}

// statusAPI is the GitHub API origin statuses are posted to.
func (h *Hub) statusAPI() string {
	if h.opt.StatusAPI != "" {
		return h.opt.StatusAPI
	}
	return ghstatus.DefaultBaseURL
}
