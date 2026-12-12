// Package manifest parses and validates the repo manifest `.ciproxy.yaml`
// (DESIGN §2.1) and computes effective jobs and their canonical hash.
package manifest

import "time"

// Manifest is `.ciproxy.yaml` as parsed.
type Manifest struct {
	Version   int                 `yaml:"version" json:"version"`
	Project   string              `yaml:"project" json:"project"` // required, [a-z0-9-]+
	Defaults  Defaults            `yaml:"defaults,omitempty" json:"defaults,omitzero"`
	Supersede Supersede           `yaml:"supersede,omitempty" json:"supersede,omitzero"`
	Jobs      map[string]Job      `yaml:"jobs" json:"jobs"`
	Groups    map[string][]string `yaml:"groups,omitempty" json:"groups,omitempty"`
}

// Defaults are merged into every job that leaves the field unset.
type Defaults struct {
	Timeout   Duration  `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	Workspace Workspace `yaml:"workspace,omitempty" json:"workspace,omitempty"`
	Retry     Retry     `yaml:"retry,omitempty" json:"retry,omitempty"`
}

// Supersede scopes auto-supersede (§4.6).
type Supersede struct {
	BranchesIgnore []string `yaml:"branches_ignore,omitempty" json:"branches_ignore,omitempty"` // doublestar globs
}

// Job is one job as written, and also the effective job after defaults are
// merged: the effective form is what legs.job_json stores, what the cache key
// hashes, and what DispatchRequest.Job and a worker assignment carry.
type Job struct {
	Shards      ShardCount        `yaml:"shards,omitempty" json:"-"` // manifest only, resolved before dispatch
	ShardGroup  string            `yaml:"-" json:"-"`                // hub scheduling metadata, omitted on the wire
	Name        string            `yaml:"-" json:"name"`             // the key under `jobs`; set by the parser
	Requires    Requires          `yaml:"requires,omitempty" json:"requires"`
	Paths       []string          `yaml:"paths,omitempty" json:"paths,omitempty"`               // doublestar globs; omitted = whole tree
	PathsIgnore []string          `yaml:"paths_ignore,omitempty" json:"paths_ignore,omitempty"` // doublestar globs
	Env         map[string]string `yaml:"env,omitempty" json:"env,omitempty"`
	Cache       []CacheDir        `yaml:"cache,omitempty" json:"cache,omitempty"`
	Run         []string          `yaml:"run" json:"run"` // each entry is one script; first non-zero exit stops the job
	Container   *Container        `yaml:"container,omitempty" json:"container,omitempty"`
	After       []string          `yaml:"after,omitempty" json:"after,omitempty"` // ordering and gating only
	Artifacts   []string          `yaml:"artifacts,omitempty" json:"artifacts,omitempty"`
	Secrets     []string          `yaml:"secrets,omitempty" json:"secrets,omitempty"` // names defined in hub config
	Timeout     Duration          `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	Workspace   Workspace         `yaml:"workspace,omitempty" json:"workspace,omitempty"`
	Retry       Retry             `yaml:"retry,omitempty" json:"retry,omitempty"`
	Dedupe      *bool             `yaml:"dedupe,omitempty" json:"dedupe,omitempty"` // nil = unset; never nil in an effective job
	Shell       Shell             `yaml:"shell,omitempty" json:"shell,omitempty"`   // "" = the platform default, chosen at execution
}

// Requires selects the providers and platforms a job may run on.
type Requires struct {
	OS       StringList `yaml:"os,omitempty" json:"os,omitempty"`     // a list declares equivalent platforms
	Arch     StringList `yaml:"arch,omitempty" json:"arch,omitempty"` // a list declares equivalent platforms
	Docker   bool       `yaml:"docker,omitempty" json:"docker,omitempty"`
	Tags     []string   `yaml:"tags,omitempty" json:"tags,omitempty"` // must be a subset of the provider's
	MinTrust TrustLevel `yaml:"min_trust,omitempty" json:"min_trust,omitempty"`
}

// CacheDir is one `cache` entry: directories kept warm under a templated key.
type CacheDir struct {
	Key   string   `yaml:"key" json:"key"`
	Paths []string `yaml:"paths" json:"paths"`
}

// ContainerFallback controls what happens when a job with a container runs on
// a worker without Docker (R6-7).
type ContainerFallback string

const (
	// ContainerFallbackNative allows a worker with docker=false to run the job
	// natively instead of requiring Docker.
	ContainerFallbackNative ContainerFallback = "native"
)

// Container runs the job's steps inside `docker run`, workspace at /work.
// Exactly one of Image or Dockerfile must be set.
type Container struct {
	Image      string            `yaml:"image,omitempty" json:"image,omitempty"`
	Dockerfile string            `yaml:"dockerfile,omitempty" json:"dockerfile,omitempty"`
	Fallback   ContainerFallback `yaml:"fallback,omitempty" json:"fallback,omitempty"`
}

// StringList is a field written as a scalar or a list. Its canonical form,
// in JSON and in the hash, is always a list. Its (un)marshal methods belong
// to the manifest parser.
type StringList []string

// Duration is a time.Duration written as a Go duration string ("30m") in
// YAML and JSON. Its (un)marshal methods belong to the manifest parser.
type Duration time.Duration

// TrustLevel is a trust zone as written in manifests and config.
type TrustLevel string

// Trust levels, ordered: hosted-ci < private-vm < local.
const (
	TrustHostedCI  TrustLevel = "hosted-ci" // default
	TrustPrivateVM TrustLevel = "private-vm"
	TrustLocal     TrustLevel = "local"
)

// Workspace is the checkout rule of §2.1.
type Workspace string

const (
	WorkspaceClean Workspace = "clean" // default: checkout -f, then clean -fdx sparing declared cache paths
	WorkspaceReuse Workspace = "reuse" // ignored files survive; the author owns staleness
)

// Retry is the retry policy of §2.1 and §4.2.
type Retry string

const (
	RetryInfra Retry = "infra" // default: one retry after a proven infrastructure failure
	RetryNever Retry = "never" // side effects: never retried, never cached
)

// Shell runs each `run` entry.
type Shell string

const (
	ShellBash Shell = "bash" // unix default
	ShellSh   Shell = "sh"
	ShellPwsh Shell = "pwsh" // Windows default
	ShellCmd  Shell = "cmd"
)
