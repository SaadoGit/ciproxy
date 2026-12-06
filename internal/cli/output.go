package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"
	"unicode/utf8"

	"github.com/SaadoGit/ciproxy/internal/config"
	"github.com/SaadoGit/ciproxy/internal/wire"
)

// Output of the client commands: human text, or JSON for an agent. Nothing
// here prints a credential: the client holds its token only in a header.

// writeJSON writes v as one compact JSON line.
func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}

// runOutput is the final object of `run --json` (DESIGN §1). exit_code is the
// process exit code; state tells a job's own code from a ciproxy one.
type runOutput struct {
	RunID    string      `json:"run_id"`
	State    string      `json:"state"`
	ExitCode int         `json:"exit_code"`
	Legs     []legOutput `json:"legs"`
}

type legOutput struct {
	Job         string          `json:"job"`
	State       string          `json:"state"`
	Reason      string          `json:"reason"`
	ExitCode    *int            `json:"exit_code"`
	Provider    string          `json:"provider"`
	Attempts    int             `json:"attempts"` // how many attempts the leg made
	ExternalURL string          `json:"external_url"`
	CachedFrom  string          `json:"cached_from"` // the attempt a cached leg serves, else ""
	Artifacts   []wire.Artifact `json:"artifacts"`
}

// buildRunOutput renders the last view of a run. artifacts maps a job to the
// files of its result attempt.
func buildRunOutput(r wire.Run, artifacts map[string][]wire.Artifact, code int) runOutput {
	out := runOutput{RunID: r.ID, State: string(r.State), ExitCode: code, Legs: []legOutput{}}
	for _, l := range r.Legs {
		lo := legOutput{Job: l.Job, State: string(l.State), Reason: string(l.Reason), ExitCode: l.ExitCode,
			Attempts: len(l.Attempts), Artifacts: []wire.Artifact{}}
		if l.Reason == wire.ReasonCached {
			lo.CachedFrom = l.ResultAttemptID
		}
		if a := resultAttempt(l); a != nil {
			lo.Provider, lo.ExternalURL = a.Provider, a.ExternalURL
		}
		if list := artifacts[l.Job]; list != nil {
			lo.Artifacts = list
		}
		out.Legs = append(out.Legs, lo)
	}
	return out
}

// resultAttempt is the leg's own attempt that serves its log and artifacts,
// else its last attempt, else nil (a cached or never-dispatched leg).
func resultAttempt(l wire.Leg) *wire.Attempt {
	for i := range l.Attempts {
		if l.Attempts[i].ID == l.ResultAttemptID {
			return &l.Attempts[i]
		}
	}
	if n := len(l.Attempts); n > 0 {
		return &l.Attempts[n-1]
	}
	return nil
}

func legOf(r wire.Run, job string) (wire.Leg, bool) {
	for _, l := range r.Legs {
		if l.Job == job {
			return l, true
		}
	}
	return wire.Leg{}, false
}

// runExit is the exit code of a finished run (DESIGN §1):
//
//	passed (cached included)                       0
//	canceled or superseded                         79
//	manifest error read by the hub                 64
//	failed, the target is one job that failed      its own exit code (1 when unknown or out of range)
//	failed otherwise (a group, a failed prerequisite) 1
//	errored, some leg errored for another reason than no_provider   70
//	errored, every errored leg had no eligible provider              75
func runExit(r wire.Run) int {
	switch r.State {
	case wire.RunPassed:
		return exitOK
	case wire.RunCanceled:
		return exitCanceled
	case wire.RunActive:
		return exitInfra // not finished: the caller should not ask
	}
	if kind, _, _ := strings.Cut(r.Error, ":"); kind != "" {
		if kind == wire.RunErrorManifest {
			return exitUsage
		}
		return exitInfra // source_timeout, or a code this client does not know
	}
	if r.State == wire.RunFailed {
		if l, ok := legOf(r, r.Target); ok && l.State == wire.LegFailed && l.ExitCode != nil && *l.ExitCode > 0 && *l.ExitCode <= 255 {
			return *l.ExitCode
		}
		return exitFailed
	}
	code := exitInfra
	for _, l := range r.Legs {
		if l.State == wire.LegErrored && l.Reason != wire.ReasonNoProvider {
			return exitInfra
		}
		if l.State == wire.LegErrored {
			code = exitNoProvider
		}
	}
	return code
}

func stamp(unix int64) string {
	if unix == 0 {
		return "-"
	}
	return time.Unix(unix, 0).Local().Format("Jan _2 15:04:05")
}

func short(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

func exitText(p *int) string {
	if p == nil {
		return "-"
	}
	return fmt.Sprint(*p)
}

func table(w io.Writer) *tabwriter.Writer { return tabwriter.NewWriter(w, 0, 4, 2, ' ', 0) }

// printRunSummary is the human end of `run`: one line per leg, on stderr.
func printRunSummary(w io.Writer, r wire.Run, code int) {
	fmt.Fprintf(w, "ciproxy: run %s %s (exit %d)\n", r.ID, r.State, code)
	if r.Error != "" {
		fmt.Fprintf(w, "  error: %s\n", r.Error)
	}
	if r.CancelReason != "" {
		fmt.Fprintf(w, "  canceled: %s\n", r.CancelReason)
		if r.SupersededBy != "" {
			fmt.Fprintf(w, "  superseded by run %s\n", r.SupersededBy)
		}
	}
	tw := table(w)
	for _, l := range r.Legs {
		state := string(l.State)
		if l.Reason != "" {
			state += " (" + string(l.Reason) + ")"
		}
		prov, url := "", ""
		if a := resultAttempt(l); a != nil {
			prov, url = a.Provider, a.ExternalURL
			if a.ErrMsg != "" && l.State == wire.LegErrored {
				state += ": " + a.ErrMsg
			}
		}
		fmt.Fprintf(tw, "  %s\t%s\texit %s\t%s\t%s\n", l.Job, state, exitText(l.ExitCode), prov, url)
	}
	_ = tw.Flush()
}

// printRun is `status RUN`: the run, its legs and each leg's attempts.
func printRun(w io.Writer, r wire.Run) {
	fmt.Fprintf(w, "run %s  %s/%s  %s\n", r.ID, r.Project, r.Target, r.State)
	if r.Title != "" {
		fmt.Fprintf(w, "  title: %s\n", r.Title)
	}
	fmt.Fprintf(w, "  branch %s  commit %s  source %s  client %s  created %s  finished %s\n",
		orDash(r.Branch), short(r.Commit), r.SourceState, orDash(r.Client), stamp(r.CreatedAt), stamp(r.FinishedAt))
	if r.Description != "" {
		fmt.Fprintf(w, "  description:\n    %s\n", strings.ReplaceAll(r.Description, "\n", "\n    "))
	}
	if r.Error != "" {
		fmt.Fprintf(w, "  error: %s\n", r.Error)
	}
	if r.CancelReason != "" {
		fmt.Fprintf(w, "  canceled: %s %s\n", r.CancelReason, r.SupersededBy)
	}
	tw := table(w)
	for _, l := range r.Legs {
		state := string(l.State)
		if l.Reason != "" {
			state += " (" + string(l.Reason) + ")"
		}
		fmt.Fprintf(tw, "  %s\t%s\texit %s\n", l.Job, state, exitText(l.ExitCode))
		for _, a := range l.Attempts {
			note := a.ErrMsg
			if a.ExternalURL != "" {
				note = strings.TrimSpace(a.ExternalURL + " " + note)
			}
			fmt.Fprintf(tw, "    #%d\t%s on %s (%s)\texit %s\t%s\n", a.Seq, a.State, a.Provider, a.Platform, exitText(a.ExitCode), note)
		}
	}
	_ = tw.Flush()
}

// truncate cuts s to n runes, the last one an ellipsis when it cut.
func truncate(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n-1]) + "…"
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// statusTitleRunes is how much of a title one `status` line shows.
const statusTitleRunes = 40

// printStatus is `status`: recent runs, the queue and the providers. Each
// run line ends with its title, truncated.
func printStatus(w io.Writer, st wire.Status) {
	fmt.Fprintln(w, "RUNS")
	tw := table(w)
	for _, r := range st.Runs {
		fmt.Fprintf(tw, "  %s\t%s/%s\t%s\t%s\t%s", r.ID, r.Project, r.Target, r.State, orDash(r.Branch), stamp(r.CreatedAt))
		if r.Title != "" {
			fmt.Fprintf(tw, "\t%s", truncate(r.Title, statusTitleRunes))
		}
		fmt.Fprintln(tw)
	}
	_ = tw.Flush()
	fmt.Fprintln(w, "QUEUE")
	tw = table(w)
	for _, q := range st.Queue {
		fmt.Fprintf(tw, "  %s\t%s\tsince %s\n", q.RunID, q.Job, stamp(q.RunnableAt))
	}
	_ = tw.Flush()
	fmt.Fprintln(w, "PROVIDERS")
	printProviders(w, st.Providers, false)
}

// printProviders is the table of `providers`; detail adds the probe lines.
func printProviders(w io.Writer, ps []wire.ProviderStatus, detail bool) {
	tw := table(w)
	for _, p := range ps {
		health := "healthy"
		switch {
		case p.Disabled:
			health = "disabled"
		case !p.Healthy:
			health = "unhealthy"
		case p.CooldownUntil > 0 && time.Unix(p.CooldownUntil, 0).After(time.Now()):
			health = "cooldown " + string(p.CooldownClass) + " until " + stamp(p.CooldownUntil)
		}
		quota := "unmetered"
		if q := p.Quota; q != nil {
			quota = fmt.Sprintf("%.0f+%.0f/%.0f min", q.UsedMin, q.ReservedMin, q.LimitMin)
			if q.OverageMin > 0 {
				quota += fmt.Sprintf(" OVERAGE %.0f", q.OverageMin)
			}
		}
		extra := p.LastError
		if p.Worker != nil {
			// A worker over its load thresholds stops accepting and runs stay
			// queued: say so here, not only in --json.
			load := "accepting"
			if !p.Worker.Load.Accepting {
				if r := p.Worker.Load.Reason; r != "" {
					load = fmt.Sprintf("NOT accepting (%s)", r)
				} else {
					load = fmt.Sprintf("NOT accepting (cpu %.2f, mem free %d MB)", p.Worker.Load.CPU, p.Worker.Load.MemFreeMB)
				}
			}
			plat := p.Worker.Caps.OS + "/" + p.Worker.Caps.Arch
			if cp := p.Worker.Caps.ContainerPlatform; cp != "" {
				plat += " +" + cp + " (docker)" // R6-9: container jobs only
			}
			extra = strings.TrimSpace(fmt.Sprintf("worker %s %s seen %s %s", plat, load, stamp(p.Worker.LastSeenAt), extra))
		}
		if pw := p.Power; pw != nil {
			driver := pw.Driver
			if pw.Mode != "" && pw.Mode != config.PowerModeStop {
				driver += "/" + pw.Mode
			}
			extra = strings.TrimSpace(fmt.Sprintf("power %s (%s) %s", pw.State, driver, extra))
		}
		if p.Dynamic {
			extra = strings.TrimSpace("dynamic " + extra)
		}
		fmt.Fprintf(tw, "  %s\t%s\t%s\tprio %d\t%s\tlive %d\t%s\t%s\n", p.ID, p.Type, p.Trust, p.Priority, health, p.LiveAttempts, quota, extra)
	}
	_ = tw.Flush()
	if detail {
		for _, p := range ps {
			for _, line := range p.Detail {
				fmt.Fprintf(w, "  %s: %s\n", p.ID, line)
			}
		}
	}
}
