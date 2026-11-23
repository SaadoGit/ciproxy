package wire

// State vocabularies, exactly the values the CHECK constraints and comments
// of DESIGN §2.3 allow. The store persists them and the run view carries
// them, so client and hub share one definition.

// RunState is runs.state.
type RunState string

const (
	RunActive   RunState = "active"
	RunPassed   RunState = "passed"
	RunFailed   RunState = "failed"
	RunErrored  RunState = "errored"
	RunCanceled RunState = "canceled"
)

// SourceState is runs.source_state; ready and pending are also the `source`
// of a submit response.
type SourceState string

const (
	SourcePending SourceState = "pending"
	SourceReady   SourceState = "ready"
	SourceFailed  SourceState = "failed"
)

// CancelReason is runs.cancel_reason.
type CancelReason string

const (
	CancelNone       CancelReason = ""
	CancelUser       CancelReason = "user"
	CancelSuperseded CancelReason = "superseded"
)

// RunError codes start runs.error, optionally followed by ": " and a
// scrubbed detail.
const (
	RunErrorManifest      = "manifest"       // the manifest read from the pinned commit is invalid (§5.3)
	RunErrorSourceTimeout = "source_timeout" // pending for 10 minutes (§5.3)
)

// LegState is legs.state (§4.2). Terminal: passed failed errored canceled skipped.
type LegState string

const (
	LegBlocked  LegState = "blocked"
	LegQueued   LegState = "queued"
	LegAssigned LegState = "assigned"
	LegRunning  LegState = "running"
	LegPassed   LegState = "passed"
	LegFailed   LegState = "failed"
	LegErrored  LegState = "errored"
	LegCanceled LegState = "canceled"
	LegSkipped  LegState = "skipped"
)

// LegReason is legs.reason.
type LegReason string

const (
	ReasonNone             LegReason = ""
	ReasonCached           LegReason = "cached"
	ReasonDepFailed        LegReason = "dep_failed"
	ReasonSuperseded       LegReason = "superseded"
	ReasonUser             LegReason = "user"
	ReasonNoProvider       LegReason = "no_provider"
	ReasonRetriesExhausted LegReason = "retries_exhausted"
	ReasonTimeout          LegReason = "timeout"
	ReasonProviderCanceled LegReason = "provider_canceled"
	ReasonOutcomeUnknown   LegReason = "outcome_unknown"
	ReasonDispatchUnknown  LegReason = "dispatch_unknown"
)

// AttemptState is attempts.state. Live: dispatching, running.
type AttemptState string

const (
	AttemptDispatching AttemptState = "dispatching"
	AttemptRunning     AttemptState = "running"
	AttemptPassed      AttemptState = "passed"
	AttemptFailed      AttemptState = "failed"
	AttemptInfraError  AttemptState = "infra_error"
	AttemptCanceled    AttemptState = "canceled"
	AttemptLost        AttemptState = "lost"
	AttemptUnknown     AttemptState = "unknown"
)

// ErrClass is attempts.err_class and provider_health.cooldown_class: the five
// adapter classes of §3/§4.4 plus the hub's own infra_error causes (§3.1, §3.2).
type ErrClass string

const (
	ErrClassNone           ErrClass = ""
	ErrClassRateLimit      ErrClass = "rate_limit"
	ErrClassAuth           ErrClass = "auth"
	ErrClassTransient      ErrClass = "transient"
	ErrClassQuota          ErrClass = "quota"
	ErrClassInvalid        ErrClass = "invalid"
	ErrClassSourceMismatch ErrClass = "source_mismatch" // the vendor built, or the result names, another commit or attempt
	ErrClassSetup          ErrClass = "setup"           // vendor failed with no result file: checkout or install broke
)

// ArtifactsState is attempts.artifacts_state.
type ArtifactsState string

const (
	ArtifactsUnset      ArtifactsState = ""
	ArtifactsComplete   ArtifactsState = "complete"
	ArtifactsIncomplete ArtifactsState = "incomplete" // uncacheable; `run --out` exits 70
)
