package wire

import (
	"encoding/json"
	"errors"
	"fmt"
	"unicode"

	"github.com/SaadoGit/ciproxy/internal/manifest"
)

// Client ↔ hub DTOs (§5.1). Times are unix seconds on the hub's clock; 0
// means unset.

// Size limits of a run's registry texts (R6-3), in bytes.
const (
	MaxTitleBytes       = 120
	MaxDescriptionBytes = 2000
)

// CheckRunTexts reports why a submission's title or description is refused:
// the title is one line of at most MaxTitleBytes, the description at most
// MaxDescriptionBytes, and neither carries a control character except '\n'
// in the description. The error starts with "title:" or "description:".
// Both `run` and the hub apply it; an empty text passes.
func CheckRunTexts(title, description string) error {
	switch {
	case len(title) > MaxTitleBytes:
		return fmt.Errorf("title: %d bytes, at most %d", len(title), MaxTitleBytes)
	case hasControl(title, false):
		return errors.New("title: must be one line without control characters")
	case len(description) > MaxDescriptionBytes:
		return fmt.Errorf("description: %d bytes, at most %d", len(description), MaxDescriptionBytes)
	case hasControl(description, true):
		return errors.New("description: control characters other than newline are not allowed")
	}
	return nil
}

func hasControl(s string, newlineOK bool) bool {
	for _, r := range s {
		if unicode.IsControl(r) && !(newlineOK && r == '\n') {
			return true
		}
	}
	return false
}

// RunFlags are the per-run options of `run`; the store keeps them as
// runs.flags_json.
type RunFlags struct {
	NoCache       bool   `json:"no_cache,omitempty"`
	NoSupersede   bool   `json:"no_supersede,omitempty"`
	Provider      string `json:"provider,omitempty"` // --provider ID: pin the run to one provider
	Report        bool   `json:"report,omitempty"`
	SkipPreflight bool   `json:"skip_preflight,omitempty"`
}

// SubmitRequest is the body of POST /v1/runs. Idempotent per SubmissionID.
type SubmitRequest struct {
	SubmissionID string   `json:"submission_id"`
	Project      string   `json:"project"`
	Commit       string   `json:"commit"` // full SHA
	Branch       string   `json:"branch"` // "" for detached HEAD
	Target       string   `json:"target"` // job or group
	Flags        RunFlags `json:"flags"`
	// Title and Description say what the run is for (R6-3). Omitted when
	// empty, so a submission without them is a v0.1 body.
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
}

// SubmitResponse answers POST /v1/runs.
type SubmitResponse struct {
	RunID  string      `json:"run_id"`
	Source SourceState `json:"source"`         // ready | pending
	Have   []string    `json:"have,omitempty"` // tips the hub already holds: the client bundles --not these
}

// Run is the run view of GET /v1/runs/{id}?wait=VERSION: the run, its legs
// and each leg's attempts. GET /v1/status lists runs without legs.
type Run struct {
	ID           string       `json:"id"`
	Project      string       `json:"project"`
	Target       string       `json:"target"`
	Branch       string       `json:"branch"`
	Commit       string       `json:"commit"`
	Title        string       `json:"title"`       // redacted by the hub (R6-3)
	Description  string       `json:"description"` // redacted by the hub
	Client       string       `json:"client"`      // hub.clients[].name of the token that submitted
	SourceState  SourceState  `json:"source_state"`
	State        RunState     `json:"state"`
	CancelReason CancelReason `json:"cancel_reason,omitempty"`
	SupersededBy string       `json:"superseded_by,omitempty"`
	Error        string       `json:"error,omitempty"` // RunError code, then optional detail
	Flags        RunFlags     `json:"flags"`
	Version      int64        `json:"version"` // the long-poll key
	CreatedAt    int64        `json:"created_at"`
	FinishedAt   int64        `json:"finished_at,omitempty"`
	Legs         []Leg        `json:"legs,omitempty"`
}

// Leg is one job of a run.
type Leg struct {
	ID              string    `json:"id"`
	Job             string    `json:"job"`
	State           LegState  `json:"state"`
	Reason          LegReason `json:"reason,omitempty"`
	After           []string  `json:"after,omitempty"`
	ExitCode        *int      `json:"exit_code,omitempty"`
	AttemptID       string    `json:"attempt_id,omitempty"`        // current attempt while assigned or running
	ResultAttemptID string    `json:"result_attempt_id,omitempty"` // attempt whose log and artifacts this leg serves; on a cache hit, the cached one
	RunnableAt      int64     `json:"runnable_at,omitempty"`
	FinishedAt      int64     `json:"finished_at,omitempty"`
	Attempts        []Attempt `json:"attempts,omitempty"` // this leg's own attempts, by seq
}

// Attempt is one dispatch of a leg to a provider.
type Attempt struct {
	ID                string         `json:"id"` // also the lease ID and the vendor correlation key
	Seq               int            `json:"seq"`
	Provider          string         `json:"provider"`
	Platform          string         `json:"platform"` // "os/arch"
	State             AttemptState   `json:"state"`
	CancelRequestedAt int64          `json:"cancel_requested_at,omitempty"`
	ErrClass          ErrClass       `json:"err_class,omitempty"`
	ErrMsg            string         `json:"err_msg,omitempty"`
	ExternalID        string         `json:"external_id,omitempty"`
	ExternalURL       string         `json:"external_url,omitempty"`
	ExitCode          *int           `json:"exit_code,omitempty"`
	LogBytes          int64          `json:"log_bytes"` // public log bytes committed
	LogComplete       bool           `json:"log_complete"`
	ArtifactsState    ArtifactsState `json:"artifacts_state,omitempty"`
	BilledMin         float64        `json:"billed_min"`
	BilledEstimated   bool           `json:"billed_estimated,omitempty"`
	CreatedAt         int64          `json:"created_at"`
	StartedAt         int64          `json:"started_at,omitempty"`
	FinishedAt        int64          `json:"finished_at,omitempty"`
}

// Status is the body of GET /v1/status: runs, the queue and the providers
// (the `status` and `providers` commands both read it).
type Status struct {
	Runs      []Run            `json:"runs"`
	Queue     []QueuedLeg      `json:"queue"`
	Providers []ProviderStatus `json:"providers"`
}

// QueuedLeg is one leg waiting for a provider, in scheduling (FIFO) order.
type QueuedLeg struct {
	RunID      string `json:"run_id"`
	Job        string `json:"job"`
	RunnableAt int64  `json:"runnable_at"`
}

// ProviderStatus is one provider's health, load and quota. It is also the
// answer of POST /v1/providers/{id}/probe.
type ProviderStatus struct {
	ID                  string       `json:"id"`
	Type                string       `json:"type"`
	Trust               string       `json:"trust"` // hosted-ci | private-vm | local
	Priority            int          `json:"priority"`
	Healthy             bool         `json:"healthy"`
	CooldownUntil       int64        `json:"cooldown_until,omitempty"`
	CooldownClass       ErrClass     `json:"cooldown_class,omitempty"`
	ConsecutiveFailures int          `json:"consecutive_failures,omitempty"`
	LastError           string       `json:"last_error,omitempty"`
	LastProbeAt         int64        `json:"last_probe_at,omitempty"`
	LastOKAt            int64        `json:"last_ok_at,omitempty"`
	LiveAttempts        int          `json:"live_attempts"`       // canceled ones still running at the vendor included
	Platforms           []string     `json:"platforms,omitempty"` // "os/arch"
	Detail              []string     `json:"detail,omitempty"`    // probe lines
	Quota               *QuotaStatus `json:"quota,omitempty"`     // nil = unmetered
	Worker              *WorkerState `json:"worker,omitempty"`    // worker providers only
	Power               *PowerStatus `json:"power,omitempty"`     // power-managed worker providers only (R6-4)
	Dynamic             bool         `json:"dynamic,omitempty"`   // registered dynamically via POST /v1/providers (R6-8)
	Disabled            bool         `json:"disabled,omitempty"`  // administratively disabled from routing new jobs
}

// PowerStatus is the hub's runtime view of a power-managed worker (R6-4, R6-8).
type PowerStatus struct {
	Driver        string `json:"driver"`
	Mode          string `json:"mode,omitempty"` // stop | ephemeral (R6-8)
	State         string `json:"state"`          // unknown | stopped | starting | running | stopping
	IdleTimeoutS  int64  `json:"idle_timeout_s"`
	WakePenalty   int    `json:"wake_penalty,omitempty"`
	IdleSince     int64  `json:"idle_since,omitempty"`
	WakeStartedAt int64  `json:"wake_started_at,omitempty"`
	LastError     string `json:"last_error,omitempty"`
}

// PowerRequest is the body of POST /v1/providers/{id}/power (R6-4).
type PowerRequest struct {
	Action string `json:"action"` // wake | sleep | status
}

// ProviderDisabledRequest is the body of POST /v1/providers/{id}/disabled.
type ProviderDisabledRequest struct {
	Disabled bool `json:"disabled"`
}

// CreateProviderRequest is the body of POST /v1/providers (R6-8).
// Registers a dynamic worker provider live without restarting the hub.
type CreateProviderRequest struct {
	ID       string              `json:"id"`
	Trust    manifest.TrustLevel `json:"trust,omitempty"`    // private-vm (default) | local
	Priority int                 `json:"priority,omitempty"` // default 90
	Power    json.RawMessage     `json:"power,omitempty"`    // optional JSON config.Power
}

// CreateProviderResponse answers POST /v1/providers (R6-8).
// Token is the one-time generated worker bearer token; it is never returned again.
type CreateProviderResponse struct {
	Provider ProviderStatus `json:"provider"`
	Token    string         `json:"token"`
}

// QuotaStatus is the ledger row of the current period. Overage is
// used + reserved beyond the limit: recorded and shown, never hidden (§4.4).
type QuotaStatus struct {
	PeriodStart int64   `json:"period_start"`
	PeriodEnd   int64   `json:"period_end"`
	LimitMin    float64 `json:"limit_min"`
	UsedMin     float64 `json:"used_min"`
	ReservedMin float64 `json:"reserved_min"`
	OverageMin  float64 `json:"overage_min,omitempty"`
	HardStop    bool    `json:"hard_stop"`
	AdjustedAt  int64   `json:"adjusted_at,omitempty"`
}

// WorkerState is what the hub last heard from a worker.
type WorkerState struct {
	BootID       string     `json:"boot_id"`
	SessionEpoch int64      `json:"session_epoch"`
	Version      string     `json:"version"`
	Caps         WorkerCaps `json:"caps"`
	Load         WorkerLoad `json:"load"`
	LastSeenAt   int64      `json:"last_seen_at,omitempty"`
}

// ArtifactList is the body of GET /v1/runs/{id}/legs/{job}/artifacts: the
// files of the leg's result attempt (§5.6). ciproxy-result.json is not listed.
type ArtifactList struct {
	Attempt   string     `json:"attempt"` // "" when the leg has no result attempt yet
	Artifacts []Artifact `json:"artifacts"`
}

// Artifact is one file of an attempt, by slash-separated path.
type Artifact struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
}

// UsageAdjust is the body of POST /v1/providers/{id}/usage
// (`providers --set-used ID=MIN`): sets used minutes of the current period.
type UsageAdjust struct {
	UsedMin float64 `json:"used_min"`
}
