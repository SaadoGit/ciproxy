// Package stubs holds the names a generated hosted-CI stub and its adapter
// must agree on (DESIGN §7.2, §7.4). This file is the single definition: the
// adapters build requests and recognise runs with it, the stub generator
// writes workflows with it, and TestStub_ContractMatchesAdapters checks both
// against it. It is a frozen observable contract after C3 (W3, R6): a change
// needs a written design-change note.
package stubs

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/SaadoGit/ciproxy/internal/wire"
)

// GitHub Actions workflow_dispatch input names (§7.2). Every input reaches a
// stub step through `env:` (see the Env* names), never interpolated into a
// `run:` script. runs_on and timeout_min feed `runs-on` and `timeout-minutes`,
// which are not scripts.
const (
	InputAttempt    = "attempt"     // the attempt ID: correlation key of Reconcile
	InputJob        = "job"         // the manifest job to run
	InputSHA        = "sha"         // the full commit the stub checks out and `exec` verifies
	InputRunsOn     = "runs_on"     // one runner label
	InputTimeoutMin = "timeout_min" // job timeout in whole minutes, decimal
)

// GitHubInputs is the dispatch payload of §7.2. Every workflow_dispatch input
// is a string on the wire; Map is the one encoding adapter and stub share.
type GitHubInputs struct {
	Attempt    string
	Job        string
	SHA        string
	RunsOn     string
	TimeoutMin int
}

// Map returns the `inputs` object of the dispatch request.
func (g GitHubInputs) Map() map[string]string {
	return map[string]string{
		InputAttempt:    g.Attempt,
		InputJob:        g.Job,
		InputSHA:        g.SHA,
		InputRunsOn:     g.RunsOn,
		InputTimeoutMin: strconv.Itoa(g.TimeoutMin),
	}
}

// Environment variable names (§7.4). Codemagic receives them as build
// variables; a GitHub stub binds them from the dispatch inputs under the same
// names (GitHubEnv), so both stubs run the same command (ExecCommand).
const (
	EnvAttempt = "CIPROXY_ATTEMPT"
	EnvJob     = "CIPROXY_JOB"
	EnvSHA     = "CIPROXY_SHA"
)

// GitHubEnv maps each environment variable to the dispatch input a GitHub
// stub binds it from: `env: CIPROXY_SHA: ${{ inputs.sha }}` (§7.2).
var GitHubEnv = map[string]string{
	EnvAttempt: InputAttempt,
	EnvJob:     InputJob,
	EnvSHA:     InputSHA,
}

// CodemagicVariables returns `environment.variables` of the build request
// (§7.4).
func CodemagicVariables(attempt, job, sha string) map[string]string {
	return map[string]string{EnvAttempt: attempt, EnvJob: job, EnvSHA: sha}
}

// RunNamePrefix is the literal start of every run title a ciproxy dispatch
// produces.
const RunNamePrefix = "ciproxy "

// RunNameTemplate is the `run-name:` line value of a GitHub stub (§7.2):
// RunName(attempt) once GitHub evaluates inputs.attempt.
const RunNameTemplate = RunNamePrefix + "${{ inputs." + InputAttempt + " }}"

// attemptRe is what `ciproxy exec --attempt` accepts (internal/cli idRe), so
// every attempt ID the hub mints, and every one `exec` records, round-trips.
var attemptRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// RunName is the title of the run that executes attempt (§7.2).
func RunName(attempt string) string { return RunNamePrefix + attempt }

// ParseRunName inverts RunName: the attempt ID of a run's display_title, or
// false for any title a ciproxy dispatch did not produce. Reconcile uses it
// to pick its own run out of a workflow's recent runs (§7.2).
func ParseRunName(title string) (attempt string, ok bool) {
	attempt, found := strings.CutPrefix(title, RunNamePrefix)
	if !found || !attemptRe.MatchString(attempt) {
		return "", false
	}
	return attempt, true
}

// ArtifactName is the artifact a stub's upload step names (§7.2): one per
// attempt, so a re-run can never be mistaken for another attempt's output.
func ArtifactName(attempt string) string { return "ciproxy-" + attempt }

// OutDir is the directory a stub uploads or publishes, relative to the
// checkout: the default of `ciproxy exec --out`. It holds wire.ResultFile
// (§3.2, §5.6) and the job's artifacts.
const OutDir = "ciproxy-out"

// ResultFile is the typed result `exec` leaves in OutDir (§3.2).
const ResultFile = wire.ResultFile

// ExitSHAMismatch is `exec`'s exit code when the checkout is not --expect-sha
// (§3.2).
const ExitSHAMismatch = 86

// ExecArgs is the argv after the binary name that runs one attempt
// (§7.2, §7.4). A stub passes the shell references of the Env* variables; a
// test passes real values.
func ExecArgs(sha, attempt, job string) []string {
	return []string{"exec", "--expect-sha", sha, "--attempt", attempt, job}
}

// PlanArgs is the argv after the binary name that prints the CachePlan of job
// (§7.2).
func PlanArgs(job string) []string { return []string{"exec", "--plan", job} }

// ExecCommand is the shell line of a generated stub that runs the attempt;
// both vendors' stubs bind the Env* variables first, so it reads the job, SHA
// and attempt only from the environment.
func ExecCommand() string {
	return "ciproxy " + strings.Join(ExecArgs(`"$`+EnvSHA+`"`, `"$`+EnvAttempt+`"`, `"$`+EnvJob+`"`), " ")
}

// PlanCommand is the shell line that prints the CachePlan (see ExecCommand).
func PlanCommand() string {
	return "ciproxy " + strings.Join(PlanArgs(`"$`+EnvJob+`"`), " ")
}

// JSON keys of the cache plan line `exec --plan` prints (§7.2, reconciliation
// §8). A stub reads them by these names.
const (
	PlanKey        = "key"
	PlanRestoreKey = "restore_key"
	PlanPaths      = "paths"
)

// CachePlan is the one JSON object `ciproxy exec --plan` prints: the single
// `actions/cache` step of a GitHub stub (§7.2). Key is the exact key,
// RestoreKey the prefix that restores the previous cache after a lockfile
// bump, Paths the union of the entries' paths (never null). A job without
// cache entries prints empty strings and no paths: the stub skips the step.
type CachePlan struct {
	Key        string   `json:"key"`
	RestoreKey string   `json:"restore_key"`
	Paths      []string `json:"paths"`
}

// InstallMode is how a stub gets the ciproxy binary (§7.2).
type InstallMode string

const (
	// InstallRelease downloads a pinned release and verifies its SHA-256 for
	// the platform.
	InstallRelease InstallMode = "release"
	// InstallSource builds a pinned revision; it is used before the first
	// release exists.
	InstallSource InstallMode = "source"
)

// sourcePrefix introduces the revision of the source install mode.
const sourcePrefix = "source@"

// Install is a parsed `init --install` value.
type Install struct {
	Mode InstallMode
	Rev  string // InstallSource only: a 40-hex commit or a tag

	// InstallRelease only, filled by ParseReleaseSums: the release tag the stub
	// pins and the SHA-256 of its archive per platform ("linux_amd64" → hex).
	Version string
	Sums    map[string]string
}

// revRe admits what a commit or a tag name needs and nothing a shell or YAML
// would treat specially: the revision is written into a generated file.
var revRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,127}$`)

// ParseInstall parses `release` or `source@REV` (§1, §7.2). REV is a full
// commit SHA or a tag name; it must be safe to write into a stub verbatim.
func ParseInstall(s string) (Install, error) {
	if s == string(InstallRelease) {
		return Install{Mode: InstallRelease}, nil
	}
	rev, ok := strings.CutPrefix(s, sourcePrefix)
	switch {
	case !ok:
		return Install{}, fmt.Errorf("--install %q: want release or source@REV", s)
	case !revRe.MatchString(rev) || strings.Contains(rev, "..") || strings.Contains(rev, "//") ||
		strings.HasSuffix(rev, "/") || strings.HasSuffix(rev, ".") || strings.HasSuffix(rev, ".lock"):
		return Install{}, fmt.Errorf("--install %q: REV must be a 40-hex commit or a tag name", s)
	}
	return Install{Mode: InstallSource, Rev: rev}, nil
}

// String is the flag form ParseInstall accepts.
func (i Install) String() string {
	if i.Mode == InstallSource {
		return sourcePrefix + i.Rev
	}
	return string(i.Mode)
}
