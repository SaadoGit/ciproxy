// Package provider defines the contract every CI provider adapter implements
// (DESIGN §3). The hub's attempt runner is its only caller (§3.1).
package provider

import (
	"context"
	"encoding/json"
	"io"
	"time"

	"github.com/SaadoGit/ciproxy/internal/manifest"
)

// Trust is a provider's trust zone; it comes from hub config only (§2.2, §6.1).
type Trust int

// Trust levels, ordered: hosted-ci < private-vm < local.
const (
	TrustHostedCI Trust = iota + 1
	TrustPrivateVM
	TrustLocal
)

// RefNeed is what the provider needs on the SCM remote before it can build a
// commit (§5.4).
type RefNeed int

const (
	RefNone      RefNeed = iota // source arrives as a bundle (worker)
	RefReachable                // any user branch containing the commit (github-actions checks out by SHA)
	RefTip                      // a branch whose tip is the commit; a user branch is acceptable because the stub guards the SHA
	RefOwnedTip                 // a hub-owned branch only: nothing guards the SHA before the workflow's own steps (xcode-cloud)
)

// LogMode says how an attempt's log reaches the hub.
type LogMode int

const (
	LogPush  LogMode = iota // the provider writes the attempt log itself (worker lease route)
	LogAfter                // the hub calls StreamLogs once, after the vendor run is terminal
	LogLive                 // the hub calls StreamLogs while running (reserved for v0.2)
)

// Platform is one os/arch pair a provider can build on.
type Platform struct {
	OS   string `json:"os"`
	Arch string `json:"arch"`
}

// Info is static: config plus adapter constants.
type Info struct {
	ID         string  `json:"id"`
	Type       string  `json:"type"`
	Trust      Trust   `json:"trust"`
	Priority   int     `json:"priority"`
	Ref        RefNeed `json:"ref"`
	Logs       LogMode `json:"logs"`
	ResultFile bool    `json:"result_file"` // stub-based: the hub refines a terminal phase with ciproxy-result.json (§3.2)
}

// Status is dynamic: the Probe result, seeded from config at start and
// persisted in provider_health.status_json.
type Status struct {
	Platforms  []Platform `json:"platforms"`
	Docker     bool       `json:"docker"`
	Tags       []string   `json:"tags"`
	Jobs       []string   `json:"jobs"` // non-nil ⇒ mapped provider: serves only these "project/job" keys (null vs [] is kept)
	SlotsFree  int        `json:"slots_free"`
	SlotsTotal int        `json:"slots_total"`
	Load       float64    `json:"load"`   // 0..1, informational
	Detail     []string   `json:"detail"` // free-form lines for `providers --probe`
}

// DispatchRequest carries no secret: hub-held secrets never cross this
// interface (§6.2). AttemptID is the correlation key.
type DispatchRequest struct {
	AttemptID string        `json:"attempt_id"`
	RunID     string        `json:"run_id"`
	Project   string        `json:"project"`
	Job       manifest.Job  `json:"job"` // the effective job; Job.Name is the job's name
	Platform  Platform      `json:"platform"`
	Commit    string        `json:"commit"`     // full SHA
	Ref       string        `json:"ref"`        // branch to build; empty for RefNone and RefReachable
	CreatedAt time.Time     `json:"created_at"` // attempt creation: lower bound for Reconcile
	Timeout   time.Duration `json:"timeout"`
}

// Handle identifies one vendor build. It is persisted and survives a restart.
type Handle struct {
	ExternalID string          `json:"external_id"`    // provider-native run id
	URL        string          `json:"url"`            // human link
	Data       json.RawMessage `json:"data,omitempty"` // adapter-private, persisted; never a credential or signed URL
}

// Phase is the vendor-side state of a build as Poll reports it.
type Phase string

const (
	PhaseQueued     Phase = "queued"
	PhaseRunning    Phase = "running"
	PhasePassed     Phase = "passed"
	PhaseFailed     Phase = "failed"
	PhaseCanceled   Phase = "canceled"
	PhaseInfraError Phase = "infra_error"
)

// Progress is one Poll snapshot.
type Progress struct {
	Phase          Phase     `json:"phase"`
	ExitCode       *int      `json:"exit_code,omitempty"`
	Detail         string    `json:"detail,omitempty"`          // current step, or "timeout"
	ObservedCommit string    `json:"observed_commit,omitempty"` // what the vendor says it is building, once known
	StartedAt      time.Time `json:"started_at"`
	FinishedAt     time.Time `json:"finished_at"`
	BilledMinutes  *float64  `json:"billed_minutes,omitempty"` // provider-reported; nil ⇒ hub computes ceil(wall minutes) × weight
}

// Artifact is one file FetchArtifacts placed in the attempt's directory.
type Artifact struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
}

// Provider is the one project-defined interface (W6). Adapters start no
// goroutines and keep no job state outside Handle.Data.
type Provider interface {
	Info() Info
	Probe(ctx context.Context) (Status, error)
	Dispatch(ctx context.Context, req DispatchRequest) (Handle, error)
	Reconcile(ctx context.Context, req DispatchRequest) ([]Handle, error) // builds that may belong to this attempt; never creates one
	Poll(ctx context.Context, h Handle) (Progress, error)                 // snapshot, idempotent
	StreamLogs(ctx context.Context, h Handle, w io.Writer) error          // LogAfter and LogLive only
	Cancel(ctx context.Context, h Handle) error                           // ErrUnsupported allowed; the hub keeps polling either way
	FetchArtifacts(ctx context.Context, h Handle, dir string) ([]Artifact, error)
}
