package wire

// ResultFile is the name `ciproxy exec` writes in its output directory; the
// hub consumes it and never lists it as a user artifact (§5.6).
const ResultFile = "ciproxy-result.json"

// ResultVersion is the current value of Result.V.
const ResultVersion = 1

// Outcome is what `ciproxy exec` observed.
type Outcome string

const (
	OutcomePassed      Outcome = "passed"
	OutcomeFailed      Outcome = "failed"
	OutcomeTimeout     Outcome = "timeout"
	OutcomeSHAMismatch Outcome = "sha_mismatch" // exec exits 86
)

// Result is the typed result of §3.2: written to ResultFile by `exec`, and
// posted by a worker on POST /v1/leases/{id}/result. Times are unix seconds.
type Result struct {
	V           int     `json:"v"`
	Attempt     string  `json:"attempt"`
	Job         string  `json:"job"`
	ExpectedSHA string  `json:"expected_sha"`
	ObservedSHA string  `json:"observed_sha"`
	Outcome     Outcome `json:"outcome"`
	ExitCode    int     `json:"exit_code"`
	StartedAt   int64   `json:"started_at"`
	FinishedAt  int64   `json:"finished_at"`
	// Artifacts is set on the worker's result POST only: complete when every
	// artifact upload was accepted, incomplete otherwise. The hub treats it
	// absent or unknown as incomplete. It is ignored in the hosted result
	// file, whose artifacts the hub fetches itself.
	Artifacts ArtifactsState `json:"artifacts,omitempty"`
}
