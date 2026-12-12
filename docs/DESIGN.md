# ciproxy v0.1 — System Design (final)

Status: final for implementation. Scope: v0.1, with a v0.2 outline. Requirements: `BRIEF.md`. Reasons for every change since v1: `reconciliation.md`.
Pinned: module `github.com/SaadoGit/ciproxy` (renamed from `github.com/ciproxy/ciproxy` before the repository went public; see reconciliation D7), license Apache-2.0, `go 1.26` (D6), `CGO_ENABLED=0`.
`⚠ verify` marks the few vendor facts not yet confirmed. Each has a designed fallback, so none blocks coding.

## 0. Bets and invariants

| # | Bet | Consequence |
|---|---|---|
| B1 | The hub is the only stateful process: SQLite, one writer connection, one scheduler goroutine. | No cross-process locks, no broker. Workers, clients and hosted stubs are stateless. |
| B2 | One executor (`internal/execjob`) runs a job everywhere: worker lease, hosted stub (`ciproxy exec`), local debugging. | "Write once" holds by construction. |
| B3 | The hub dials out to hosted CI and workers dial the hub. Hosted jobs never call the hub. | Hub can sit behind NAT. No webhook receiver, no inbound port on a worker. |
| B4 | Stickiness is stateless: rendezvous hash of `(project, job, provider)` inside a priority tier. | No affinity table; routing is a pure function. |
| B5 | Path filters only scope the result-cache key. No diff-base logic. | A docs-only commit hits the previous green; a first run always runs. |
| B6 | Worker protocol is idempotent HTTP long-poll plus offset-addressed log append. No WebSocket. | Every reply is recomputed from durable state, so a lost reply needs no recovery code. |
| B7 | Shell out to `git` (≥ 2.30; ≥ 2.31 when a project's `remote.token` is set, for `GIT_CONFIG_COUNT`) and `docker`. No go-git, Docker SDK, go-github, JWT or WebSocket module. | Four direct dependencies. |

Invariants. Each one is a test target, and a change that breaks one is a design change.

| # | Invariant |
|---|---|
| I1 | Every state change is one named `store` transaction with a compare-and-set on the expected state. No network, git or file IO inside a transaction. |
| I2 | The scheduler goroutine ranks and claims. It never calls a provider, git or the network. |
| I3 | A leg has at most one live attempt. An attempt is finalized and billed exactly once. |
| I4 | No lease, dispatch or cache hit exists for a commit the hub has not pinned and read itself. |
| I5 | A job is never re-run to recover its output, and never redispatched while an earlier dispatch is unresolved. |
| I6 | A worker stops a job before the hub may give that leg to anyone else. |
| I7 | The hub deletes only remote refs it recorded creating, and only while they still point at the recorded commit. |
| I8 | A credential goes to its own origin only. It never appears in argv, URLs, handles, errors, logs or SQLite. |

## 1. Topology, commands, layout

```
ciproxy run ───HTTP──▶ ┌──────────── hub ────────────┐ ──HTTPS poll──▶ GitHub Actions / Xcode Cloud / Codemagic
(worktree, agent)      │ API · scheduler · router    │ ──git fetch/push▶ SCM remote (heads; _ciproxy/<run-id> opt-in)
ciproxy worker ─HTTP─▶ │ SQLite · bare repos · files │
(outbound long-poll)   └─────────────────────────────┘
hosted runner: generated stub → `ciproxy exec <job>` → ciproxy-result.json (never calls the hub)
```

| Command | Role | Key flags |
|---|---|---|
| `hub` | Control-plane daemon | `--config` |
| `worker` | Executor daemon; dials the hub; native or Docker | `--config` |
| `run <job\|group>` | Submit, stream logs, fetch artifacts, exit with the result | `--detach --attach RUN --no-cache --no-supersede --dirty --provider ID --report --skip-preflight --out DIR --json --title TEXT --description TEXT` |
| `exec <job>` | Run one job in the current checkout, no hub | `--expect-sha SHA --attempt ID --plan --out DIR` |
| `status [run-id]` | Runs, legs, attempts, queue | `--json --watch` |
| `cancel <run-id>` | Cancel a run | |
| `providers` | Health, quota, overage, probe, ledger adjustment, power control | `--probe ID --set-used ID=MIN --wake ID --sleep ID --json` |
| `init` | `.ciproxy.yaml` skeleton, hosted stubs, loopback bootstrap | `--stub github-actions,codemagic --install release\|source@REV --local --force` |

- `run` exit codes: `0` passed (cached included). Single job that failed: the job's own exit code (`1` when the provider cannot report one). Group that failed: `1`.
  ciproxy-originated: `64` usage or manifest, `69` hub unreachable, `70` infrastructure (errored, outcome unknown, artifact not retrievable), `75` no eligible provider within `queue_timeout`, `79` canceled or superseded, `130` interrupted.
- An interrupt cancels the run only if this invocation submitted it without `--detach`. `--attach` never cancels.
- `run --title TEXT` (one line, at most 120 bytes) and `--description TEXT` (at most 2000 bytes, newlines allowed) say what the run is for; `CIPROXY_RUN_TITLE` and `CIPROXY_RUN_DESCRIPTION` supply them when the flag is absent (a flag given empty still wins). A control character (other than `\n` in the description) or an oversize text exits `64` before anything is sent; so does a hub with `hub.require_title: true` refusing a submission without a title, naming `--title`. They are not inputs: the job hash, the cache, supersede and dedupe ignore them, and a replayed `submission_id` keeps the first submission's texts (R6-3).
- `status` shows each run's title, truncated, at the end of its line; `status RUN` shows the title, the description and the submitting client; `--json` carries `title`, `description` and `client`.
- `run --json`: logs go to stderr; stdout carries one final object `{run_id, state, exit_code, legs:[{job, state, reason, exit_code, provider, attempts, external_url, cached_from, artifacts:[…]}]}`. `state` disambiguates a job exit code that collides with a ciproxy code. In a group, each log line is prefixed `[<job>] `.
- `init --local` writes a loopback hub, one worker and a client block with generated tokens into the config home, and refuses to overwrite. `CIPROXY_HOME` overrides `~/.ciproxy` for every subcommand.
- Targets: `darwin/{arm64,amd64}`, `linux/{amd64,arm64}`, `windows/amd64`, each for hub, worker and client.

```
cmd/ciproxy/main.go            subcommand switch on stdlib flag
internal/cli/                  one file per subcommand, hubclient.go, output.go
internal/manifest/             parse, validate, DAG, globs, effective job, canonical hash
internal/config/               config.yaml, secret refs (env: file: cmd:)
internal/store/                SQLite open/migrate and the named transitions (only importer of database/sql)
internal/fsstore/              attempt-scoped files: redacted logs with cursors, artifacts under os.Root, safe unzip
internal/hub/                  api.go scheduler.go attempt.go source.go remote.go status.go janitor.go
internal/router/  internal/quota/        pure: no IO, clock passed in
internal/provider/             provider.go errors.go httpx.go
internal/provider/registry/    builds the configured providers (its own package: it imports the adapters, C1 note D7)
internal/provider/providertest/          conformance suite every adapter runs
internal/provider/{worker,githubactions,xcodecloud,codemagic,mock}/
internal/wire/                 JSON DTOs: client↔hub, worker↔hub, result file
internal/workerd/              sync loop, session, lease table, journal
internal/workspace/            mirror fetch, worktrees, clean rules, cache paths
internal/execjob/              steps, env allowlist, timeout, container mode, artifact collection, result file
internal/contain/              process-tree start, kill, sweep: unix, windows, docker labels
internal/gitx/                 treehash, bundle, snapshot, remote (fetch heads, compare-and-set push and delete)
internal/scrub/  internal/secretscan/  internal/sysload/  internal/ghstatus/  internal/stubs/
```

Import direction: `cli → hub | workerd → provider → store, fsstore, manifest, wire`. `router`, `quota`, `scrub`, `secretscan`, `sysload`, `contain` are leaves; `gitx` imports only `contain` (remote git commands run as a contained process tree, so a timeout kills git's transport helper too).
Direct modules: `modernc.org/sqlite`, `go.yaml.in/yaml/v3`, `github.com/bmatcuk/doublestar/v4`, `golang.org/x/sys`.

In-memory state and its single owner (everything else is in SQLite or on disk, and all of this is rebuilt after a restart):

| State | Owner |
|---|---|
| Held sync requests, one per worker session | `provider/worker` |
| One goroutine per live attempt, and the source tasks | `hub/attempt.go`, `hub/source.go` |
| Scheduler wake channel and deadline timer | `hub/scheduler.go` |
| Long-poll waiters per run version | `hub/api.go` |
| App Store Connect JWT (a derivable token, 15 min) | the `xcodecloud` adapter value |

## 2. Schemas

### 2.1 Repo manifest `.ciproxy.yaml`

```yaml
version: 1
project: example-app                 # required, [a-z0-9-]+; identity across clones and worktrees
defaults: {timeout: 30m, workspace: clean, retry: infra}
supersede: {branches_ignore: [main, "release/*"]}
jobs:
  fast:
    requires: {os: linux, arch: [arm64, amd64], min_trust: hosted-ci}
    paths: ["src/**", "Cargo.*"]
    paths_ignore: ["**/*.md"]
    env: {CARGO_TERM_COLOR: always}
    cache:
      - key: cargo-{{os}}-{{arch}}-{{hash "Cargo.lock"}}
        paths: [target, ~/.cargo/registry]
    run:
      - cargo fmt --check
      - cargo test --workspace
  apps:
    requires: {os: linux, docker: true, tags: [android-sdk]}
    container: {image: "ghcr.io/example-org/android-build:34"}
    after: [fast]
    artifacts: ["app/build/outputs/apk/**/*.apk"]
    run: ["./gradlew assembleRelease"]
  ios:
    requires: {os: macos, arch: arm64, tags: [xcode]}
    timeout: 45m
    run: ["xcodebuild -scheme App -destination 'generic/platform=iOS' build"]
  publish:
    requires: {os: linux, min_trust: local}
    after: [fast, apps]              # ordering and gating only: no files flow between jobs
    secrets: [NUGET_KEY]
    retry: never                     # side effects: never retried, never cached
    run:
      - dotnet pack -c Release -o out
      - dotnet nuget push out/*.nupkg -k "$NUGET_KEY"
groups:
  full: [fast, apps, ios]
```

| Field | Semantics |
|---|---|
| `shards` | Optional integer 1–32. [R6-12](spread.md) expands counts above 1 into ordinary legs named `job--i-of-n` with one-based `CIPROXY_SHARD_INDEX` and `CIPROXY_SHARD_COUNT`. Expand logical dependencies to all parts. The hub stores their logical name in `job_json` only. |
| `requires.os` / `arch` | Scalar or list. A list declares the platforms equivalent for this job: a green on one is a green for all. Among admitted platforms the cheapest quota weight wins, then list order. |
| `requires.docker`, `tags` | Provider must have Docker (implied by `container`); tags must be a subset of the provider's. |
| `requires.min_trust` | `hosted-ci` (default) < `private-vm` < `local`. Governs where source, including its whole reachable history, and secrets may go. |
| `after` | DAG edges inside one run: ordering and gating. No workspace or artifact is shared between jobs. Cycles are a validation error. |
| `paths` / `paths_ignore` | doublestar globs. They declare the job's complete inputs and scope the cache key only (§4.5). Omitted = whole tree. |
| `secrets` | Allowlist of names defined in hub config. Nothing else is injected. |
| `cache` | Directories kept warm. Worker: kept in place across `clean`. Hosted: one provider cache step from `exec --plan`. |
| `container.image` | Run steps inside `docker run`, workspace at `/work`. |
| `workspace` | `clean` (default): `checkout -f`, then `clean -fdx` sparing declared cache paths. `reuse`: ignored files survive; the author owns staleness. |
| `retry` | `infra` (default): one retry after a proven infrastructure failure; the job declares itself safe to run twice. `never`: side effects. |
| `dedupe` | `true` (default): a green result is cached. Forced `false` by `retry: never`; set `false` for jobs reading inputs the key cannot see (commit metadata, external state). |
| `shell` | `bash` (unix default), `sh`, `pwsh` (Windows default), `cmd`. Each `run` entry is one script; first non-zero exit stops the job. |

Not in the manifest, on purpose: provider names, workflow IDs, runner labels, remote URLs. Those are account facts and live in hub config.

### 2.2 User config `config.yaml` in the config home (tracked template: `ciproxy.example.yaml`)

```yaml
client:                              # read by run, status, cancel, providers
  hub: http://127.0.0.1:7878         # env CIPROXY_HUB_URL overrides
  token: env:CIPROXY_TOKEN           # env CIPROXY_TOKEN overrides
  ca: ""                             # optional PEM for a private hub certificate
hub:
  listen: 127.0.0.1:7878             # non-loopback requires tls or insecure_listen: true
  clients: [{name: dev, token: env:CIPROXY_TOKEN}]
  tls: {cert: "", key: ""}
routing: {spill_threshold: 0.85, spill_after: 60s, queue_timeout: 30m}
retention: {logs: 14d, artifacts: 7d, runs: 90d, cache: 14d}
limits: {bundle_max_mb: 2048, artifact_max_mb: 500}
secrets:
  NUGET_KEY: {source: env:NUGET_KEY, min_trust: local}        # min_trust defaults to local; values under 6 bytes are refused
projects:
  example-app:
    min_trust: hosted-ci             # floor for every job of this project
    remote:                          # publication credential: contents read/write on this repository only
      {url: "https://github.com/example-org/example-app.git", token: env:CIPROXY_PUSH_TOKEN, ephemeral_refs: true}
    commit_status: {provider: gha}   # report ciproxy/<job> through this provider's token
providers:
  - {id: mac-1, type: worker, trust: local, priority: 100, token: env:CIPROXY_WORKER_MAC1}
  - {id: linux-arm-1, type: worker, trust: private-vm, priority: 80, token: env:CIPROXY_WORKER_ARM1}
  - id: gha
    type: github-actions
    priority: 50
    token: env:GITHUB_DISPATCH_TOKEN # dispatch credential: actions write, statuses write
    max_concurrent: 4                # default 2
    projects: {example-app: {repo: example-org/example-app, workflow: ciproxy.yml, default_branch: main}}
    runners: {linux/amd64: ubuntu-24.04, linux/arm64: ubuntu-24.04-arm, windows/amd64: windows-2025, macos/arm64: macos-15}
    quota: {monthly_minutes: 2000, reset_day: 1, hard_stop: true, weights: {linux: 1, windows: 2, macos: 10}}
  - id: xcc
    type: xcode-cloud
    priority: 50
    key_id: env:ASC_KEY_ID
    issuer_id: env:ASC_ISSUER_ID
    private_key: file:keys/asc.p8
    workflows: {example-app/ios: {id: "<ciWorkflow-id>", equivalent: false}}   # mapped provider: serves only these jobs
    quota: {monthly_minutes: 1500, reset_day: 1, weights: {macos: 1}}
  - id: cm
    type: codemagic
    priority: 50
    token: env:CODEMAGIC_TOKEN
    projects: {example-app: {app_id: "<app-id>", workflows: {macos/arm64: ciproxy-macos}}}
    quota: {monthly_minutes: 500, reset_day: 1, weights: {macos: 1}}
worker:                              # read by `ciproxy worker` on that machine only
  {id: mac-1, hub: "https://hub.example.internal:7878", token: env:CIPROXY_WORKER_TOKEN, ca: "",
   slots: 2, tags: [xcode, docker], work_dir: work, max_cpu: 0.85, min_free_mem_mb: 2048}
```

- Secret refs: `env:NAME`, `file:PATH` (mode 0600 required), `cmd:COMMAND` (stdout, trimmed; the bridge to an OS keychain without CGO).
- Trust and priority come from hub config only. A worker never self-reports them. Hosted types are capped at `hosted-ci`.
- `type: external` is reserved: validation fails with "external providers arrive in v0.2".
- Config home layout: `config.yaml`, `ciproxy.db`, `repos/<project>.git`, `logs/<attempt>.log`, `artifacts/<attempt>/…`, `work/`.

### 2.3 SQLite DDL

One writer handle (`MaxOpenConns = 1`, `BEGIN IMMEDIATE`) and one read pool. Pragmas ride the DSN so every connection gets them: `journal_mode(WAL)`, `foreign_keys(1)`, `busy_timeout(5000)`, `synchronous(NORMAL)`. Schema version in `PRAGMA user_version`, currently `2`: a fresh database is created at `2`, and a version-`1` (v0.1) database is moved to `2` by three `ALTER TABLE runs ADD COLUMN` (`title`, `description`, `client`) in one transaction (R6-3). No migration framework (W-M1). Times are unix seconds on the hub's clock.

```sql
CREATE TABLE runs (
  id TEXT PRIMARY KEY, submission_id TEXT NOT NULL UNIQUE,
  project TEXT NOT NULL, target TEXT NOT NULL, branch TEXT NOT NULL DEFAULT '',
  commit_sha TEXT NOT NULL, tree_sha TEXT NOT NULL DEFAULT '',
  source_state TEXT NOT NULL CHECK (source_state IN ('pending','ready','failed')),
  state TEXT NOT NULL CHECK (state IN ('active','passed','failed','errored','canceled')),
  cancel_reason TEXT NOT NULL DEFAULT '',      -- user | superseded
  superseded_by TEXT REFERENCES runs(id), error TEXT NOT NULL DEFAULT '',   -- manifest | source_timeout | …
  flags_json TEXT NOT NULL DEFAULT '{}',       -- no_cache, no_supersede, provider, report, skip_preflight
  remote_json TEXT NOT NULL DEFAULT '{}',      -- reachable, tip, owned, push_block (§5.4)
  version INTEGER NOT NULL DEFAULT 0,          -- bumped by every transition; the long-poll key
  created_at INTEGER NOT NULL, finished_at INTEGER,
  title TEXT NOT NULL DEFAULT '', description TEXT NOT NULL DEFAULT '',   -- redacted by the hub (R6-3)
  client TEXT NOT NULL DEFAULT '');            -- hub.clients[].name of the submitting token
CREATE INDEX runs_active ON runs(project, branch, target) WHERE state = 'active';

CREATE TABLE legs (
  id TEXT PRIMARY KEY, run_id TEXT NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
  job TEXT NOT NULL, job_json TEXT NOT NULL,   -- effective job, parsed by the hub from the pinned commit
  input_hash TEXT NOT NULL, cacheable INTEGER NOT NULL, after_json TEXT NOT NULL DEFAULT '[]',
  state TEXT NOT NULL CHECK (state IN ('blocked','queued','assigned','running','passed','failed','errored','canceled','skipped')),
  reason TEXT NOT NULL DEFAULT '',             -- cached | dep_failed | superseded | user | no_provider | retries_exhausted
                                               -- | timeout | provider_canceled | outcome_unknown | dispatch_unknown
  attempt_id TEXT,                             -- current attempt while assigned or running
  result_attempt_id TEXT,                      -- attempt whose log and artifacts this leg serves (own, or the cached one)
  excluded_provider TEXT NOT NULL DEFAULT '', exit_code INTEGER, status_reported TEXT NOT NULL DEFAULT '',
  runnable_at INTEGER, finished_at INTEGER, UNIQUE (run_id, job));
CREATE INDEX legs_queued ON legs(runnable_at) WHERE state = 'queued';

CREATE TABLE attempts (
  id TEXT PRIMARY KEY, leg_id TEXT NOT NULL REFERENCES legs(id) ON DELETE CASCADE, seq INTEGER NOT NULL,
  provider_id TEXT NOT NULL, platform TEXT NOT NULL,
  state TEXT NOT NULL CHECK (state IN ('dispatching','running','passed','failed','infra_error','canceled','lost','unknown')),
  cancel_requested_at INTEGER, err_class TEXT NOT NULL DEFAULT '', err_msg TEXT NOT NULL DEFAULT '',
  external_id TEXT NOT NULL DEFAULT '', external_url TEXT NOT NULL DEFAULT '', handle_json TEXT NOT NULL DEFAULT '{}',
  session_epoch INTEGER NOT NULL DEFAULT 0, lease_acked INTEGER NOT NULL DEFAULT 0, lease_expires_at INTEGER,   -- worker attempts only
  raw_input_offset INTEGER NOT NULL DEFAULT 0, public_log_bytes INTEGER NOT NULL DEFAULT 0, log_complete INTEGER NOT NULL DEFAULT 0,
  artifacts_state TEXT NOT NULL DEFAULT '',    -- '' | complete | incomplete
  reserved_min REAL NOT NULL DEFAULT 0, reserved_period_start INTEGER,
  billed_min REAL NOT NULL DEFAULT 0, billed_estimated INTEGER NOT NULL DEFAULT 0, exit_code INTEGER,
  created_at INTEGER NOT NULL, started_at INTEGER, finished_at INTEGER, UNIQUE (leg_id, seq));
CREATE UNIQUE INDEX attempts_one_live ON attempts(leg_id) WHERE state IN ('dispatching','running');
CREATE INDEX attempts_live ON attempts(provider_id) WHERE state IN ('dispatching','running');
CREATE INDEX attempts_external ON attempts(provider_id, external_id) WHERE external_id != '';   -- §3.3: drop foreign reconcile candidates

CREATE TABLE remote_refs (                      -- refs this hub created; the only refs it may delete
  run_id TEXT PRIMARY KEY REFERENCES runs(id), ref TEXT NOT NULL, sha TEXT NOT NULL,
  state TEXT NOT NULL CHECK (state IN ('intent','pushed','deleting','deleted','moved')),
  created_at INTEGER NOT NULL, deleted_at INTEGER);

CREATE TABLE provider_quotas (
  provider_id TEXT NOT NULL, period_start INTEGER NOT NULL, period_end INTEGER NOT NULL,
  limit_min REAL NOT NULL, used_min REAL NOT NULL DEFAULT 0, reserved_min REAL NOT NULL DEFAULT 0,
  adjusted_at INTEGER, PRIMARY KEY (provider_id, period_start));

CREATE TABLE provider_health (
  provider_id TEXT PRIMARY KEY, healthy INTEGER NOT NULL DEFAULT 1,
  cooldown_until INTEGER NOT NULL DEFAULT 0, cooldown_class TEXT NOT NULL DEFAULT '',
  consecutive_failures INTEGER NOT NULL DEFAULT 0, last_error TEXT NOT NULL DEFAULT '',
  last_probe_at INTEGER, last_ok_at INTEGER, status_json TEXT NOT NULL DEFAULT '{}');

CREATE TABLE cache_entries (
  project TEXT NOT NULL, job TEXT NOT NULL, input_hash TEXT NOT NULL,
  attempt_id TEXT NOT NULL, provider_id TEXT NOT NULL, commit_sha TEXT NOT NULL,
  created_at INTEGER NOT NULL, expires_at INTEGER NOT NULL, PRIMARY KEY (project, job, input_hash));

CREATE TABLE workers (
  provider_id TEXT PRIMARY KEY, boot_id TEXT NOT NULL DEFAULT '', session_epoch INTEGER NOT NULL DEFAULT 0,
  version TEXT NOT NULL DEFAULT '', os TEXT NOT NULL DEFAULT '', arch TEXT NOT NULL DEFAULT '', docker INTEGER NOT NULL DEFAULT 0,
  tags_json TEXT NOT NULL DEFAULT '[]', slots INTEGER NOT NULL DEFAULT 0, accepting INTEGER NOT NULL DEFAULT 0,
  cpu REAL, mem_free_mb INTEGER, disk_free_mb INTEGER, last_seen_at INTEGER);
```

Logs and artifacts are files, never rows. A run row is deleted by retention only after its `remote_refs` row is `deleted` or `moved`.
IDs are 26-char time-sortable base32 (48-bit ms + 80 random bits, no dependency); ID order is creation order. The hub generates them monotonically (strictly increasing within the process, seeded from the newest run ID at start), so IDs made in the same millisecond still sort by creation.

## 3. Provider interface

```go
package provider

type Trust int
const ( TrustHostedCI Trust = iota + 1; TrustPrivateVM; TrustLocal )

type RefNeed int // what the provider needs on the SCM remote before it can build a commit (§5.4)
const (
	RefNone      RefNeed = iota // source arrives as a bundle (worker)
	RefReachable                // any user branch containing the commit (github-actions checks out by SHA)
	RefTip                      // a branch whose tip is the commit; a user branch is acceptable because the stub guards the SHA
	RefOwnedTip                 // a hub-owned branch only: nothing guards the SHA before the workflow's own steps (xcode-cloud)
)

type LogMode int
const (
	LogPush  LogMode = iota // the provider writes the attempt log itself (worker lease route)
	LogAfter                // the hub calls StreamLogs once, after the vendor run is terminal
	LogLive                 // the hub calls StreamLogs while running (reserved for v0.2)
)

type Platform struct{ OS, Arch string }

type Info struct { // static: config plus adapter constants
	ID, Type   string
	Trust      Trust
	Priority   int
	Ref        RefNeed
	Logs       LogMode
	ResultFile bool // stub-based: the hub refines a terminal phase with ciproxy-result.json (§3.2)
}

type Status struct { // dynamic: Probe result, seeded from config at start, persisted in provider_health.status_json
	Platforms             []Platform
	Docker                bool
	Tags                  []string
	Jobs                  []string // non-nil ⇒ mapped provider: serves only these "project/job" keys
	SlotsFree, SlotsTotal int
	Load                  float64  // 0..1, informational
	Detail                []string // free-form lines for `providers --probe`
}

type DispatchRequest struct { // carries no secret: hub-held secrets never cross this interface
	AttemptID, RunID, Project string // AttemptID is the correlation key
	Job       manifest.Job
	Platform  Platform
	Commit    string        // full SHA
	Ref       string        // branch to build; empty for RefNone and RefReachable
	CreatedAt time.Time     // attempt creation: lower bound for Reconcile
	Timeout   time.Duration
}

type Handle struct {
	ExternalID string          // provider-native run id
	URL        string          // human link
	Data       json.RawMessage // adapter-private, persisted, survives restart; never a credential or signed URL
}

type Phase string // "queued" | "running" | "passed" | "failed" | "canceled" | "infra_error"

type Progress struct {
	Phase          Phase
	ExitCode       *int
	Detail         string   // current step, or "timeout"
	ObservedCommit string   // what the vendor says it is building, once known
	StartedAt, FinishedAt time.Time
	BilledMinutes  *float64 // provider-reported; nil ⇒ hub computes ceil(wall minutes) × weight
}

type Artifact struct{ Name string; Size int64 }

type Provider interface {
	Info() Info
	Probe(ctx context.Context) (Status, error)
	Dispatch(ctx context.Context, req DispatchRequest) (Handle, error)
	Reconcile(ctx context.Context, req DispatchRequest) ([]Handle, error) // builds that may belong to this attempt; never creates one
	Poll(ctx context.Context, h Handle) (Progress, error)                  // snapshot, idempotent
	StreamLogs(ctx context.Context, h Handle, w io.Writer) error            // LogAfter and LogLive only
	Cancel(ctx context.Context, h Handle) error                             // ErrUnsupported allowed; the hub keeps polling either way
	FetchArtifacts(ctx context.Context, h Handle, dir string) ([]Artifact, error)
}

type ErrClass string // "rate_limit" | "auth" | "transient" | "quota" | "invalid"
type Error struct {
	Class      ErrClass
	Definite   bool          // the vendor certainly did not accept the request (4xx, refused connection). Zero value = ambiguous
	RetryAfter time.Duration
	Err        error
}
var ErrUnsupported, ErrNotFound error
```

Every DTO carries snake_case JSON tags: `Handle` is persisted, and the v0.2 plugin protocol is a transcription of these types (§8.1).
A new provider is one package plus one case in `internal/provider/registry`, and it must pass `providertest`.

### 3.1 Attempt runner (`hub/attempt.go`): the only caller of adapters

One goroutine per live attempt, started after the claim commits and again for every live attempt at hub start. Adapters start no goroutines and keep no job state outside `Handle.Data`.

1. `Dispatch`. Success ⇒ `MarkDispatched` persists the handle. Failure ⇒ §3.3.
2. `Poll` every 5s, backing off to 30s. A poll error is retried on the same handle and feeds the provider's cooldown, which stops new dispatches, not this loop. Unreachable until `timeout + 30m` ⇒ attempt `lost`.
3. `ObservedCommit` set and different from `Commit` ⇒ `Cancel`, keep polling to the vendor's terminal state, then `infra_error` (`source_mismatch`).
4. Cancel requested ⇒ `Cancel` once. `ErrUnsupported` is fine. Polling continues until the vendor run is physically terminal, so capacity and minutes stay accounted.
5. Terminal ⇒ `StreamLogs` (`LogAfter`) ⇒ `FetchArtifacts` ⇒ resolve the outcome (§3.2) ⇒ `FinalizeAttempt`. Log and artifact failures retry on the same handle (5 tries, backoff); then the attempt keeps its outcome and gets `artifacts_state = incomplete`, which makes it uncacheable and makes `run --out` exit `70`. The job is never re-run to recover output (I5).

### 3.2 Typed result

`ciproxy exec` always writes `<out>/ciproxy-result.json`, and stubs upload the output directory with `if: always()`:

```json
{"v":1,"attempt":"<id>","job":"fast","expected_sha":"<sha>","observed_sha":"<sha>",
 "outcome":"passed|failed|timeout|sha_mismatch","exit_code":0,"started_at":0,"finished_at":0}
```

The worker posts the same object on its result route, plus `"artifacts": "complete"|"incomplete"` (every upload accepted, or not); absent or unknown means `incomplete`, so an omission can never be cached. For `ResultFile` providers the hub resolves the outcome in one place, never from a step name or a process exit code:

| Vendor phase | Result file | Attempt outcome |
|---|---|---|
| `passed` | absent, or matching attempt and commit | `passed` |
| `passed` | names another attempt or commit | `infra_error` (`source_mismatch`) |
| `passed` | `failed` or `timeout` (a stub that swallowed `exec`'s exit) | `failed` with its `exit_code`; never cached |
| `passed` | `sha_mismatch` | `infra_error` (`source_mismatch`) |
| `failed` | `failed` or `timeout` | `failed` with its `exit_code` (a script that exits 86 is an ordinary failure) |
| `failed` | `sha_mismatch` | `infra_error` (`source_mismatch`) |
| `failed` | absent | `infra_error` (`setup`): checkout or install broke before the job ran |
| `canceled` | any | `canceled`; unsolicited ⇒ the leg ends `errored` (`provider_canceled`) |

`exec` itself exits with the job's code, or `86` on a SHA mismatch so the hosted step fails. Mapped workflows have no file: `failed` reports exit code `1`.

### 3.3 Dispatch recovery

The attempt row (`dispatching`) is committed before the first byte leaves the hub. After that:

| `Dispatch` outcome | Hub action |
|---|---|
| Handle | Persist, poll. |
| `Error{Definite: true}` | `infra_error`; retry rule of §4.2. Nothing was created. |
| Any other error, a timeout, or a hub restart found the attempt in `dispatching` | `Reconcile` every 2s backing off to 10s, for 2 minutes. |

`Reconcile` returns candidate handles. The hub drops any whose `ExternalID` belongs to another attempt, then applies one rule for every adapter:

| Candidates left | Result |
|---|---|
| Exactly one | Adopt it: persist the handle, poll. |
| None after the window | Not created: `infra_error`, class `transient`; retry rule applies. |
| More than one, or `ErrUnsupported` | Attempt `unknown`, leg `errored` (`dispatch_unknown`), **no redispatch**. The reservation is committed as an estimate (`billed_estimated = 1`). `status` shows the provider, time window and correlation key for the operator. |

Duplicate side effects are excluded by `retry: never`, which never redispatches whatever the outcome. `retry: infra` declares a job safe to run twice, so the residual risk of a vendor creating a build later than the window is wasted minutes, not a wrong result.

## 4. Control plane

### 4.1 Atomic transitions (`internal/store`): the only way state changes

| Transition | Guard | Effects, same transaction |
|---|---|---|
| `SubmitRun` | `submission_id` unused, else return the existing run untouched | Run inserted `pending`, or straight to `MarkSourceReady` when the commit is already pinned. |
| `MarkSourceReady` | run `pending` | Legs inserted from the hub-parsed manifest, supersede applied (§4.6), `Advance`. |
| `Advance(run)` | none | To a fixpoint: `blocked` → `queued`, `passed` (cached) or `skipped`. Run state derived. `version++`. |
| `ClaimLeg` | leg `queued`, run `active`, provider capacity, quota admission for the chosen platform | Attempt `dispatching` inserted, reservation added with its period, leg `assigned`. |
| `MarkDispatched` | attempt `dispatching` | Handle persisted, attempt `running`. |
| `SendLease` | attempt live, `lease_acked = 0`, epoch unset or current | Bound to the session epoch; `lease_expires_at` moved. |
| `RenewLease` | attempt live, session epoch matches | `lease_expires_at` moved; `lease_acked = 1`. |
| `AcceptLog` | attempt live, epoch matches, raw offset equals the cursor | Both log cursors advanced (§5.5). |
| `RequestCancel` | run `active` | Non-terminal legs `canceled`, `cancel_requested_at` set on live attempts, run `canceled`. |
| `FinalizeAttempt` | attempt live, else no-op | Terminal state. Reservation released in `reserved_period_start`. Billed minutes added once. If it is still the leg's current attempt and the leg is not terminal: leg outcome, cache entry, `Advance`. |
| `ExpireLease` | attempt live and `lease_expires_at` still the value the timer was armed with | `FinalizeAttempt` with `lost`. A renewal that lands first makes this a no-op. |

A guard that fails returns `ErrStale` and changes nothing. Callers do their IO before or after, never between `BEGIN` and `COMMIT`.
The scheduler wakes on a channel signal sent after every commit that can change a decision, and on a timer set to the earliest of: a spill deadline, a queue timeout, a lease expiry, a cooldown end.

### 4.2 Leg state machine (terminal: `passed failed errored canceled skipped`)

| From | Event | To (reason) |
|---|---|---|
| created | has unfinished `after` legs | `blocked` |
| created or `blocked` | every `after` leg `passed`; cache hit, `cacheable`, no `--no-cache` | `passed` (cached) |
| created or `blocked` | every `after` leg `passed`; no hit | `queued`, `runnable_at = now` |
| `blocked` | any `after` leg ended otherwise | `skipped` (dep_failed), propagated through the whole DAG |
| `queued` | `ClaimLeg` | `assigned` |
| `queued` | no eligible provider for `queue_timeout` | `errored` (no_provider) |
| `assigned` | attempt reports running | `running` |
| `assigned` `running` | attempt `passed` | `passed`; cache entry if allowed (§4.5) |
| `assigned` `running` | attempt `failed` (job exit ≠ 0 or job timeout) | `failed`. Never retried: it is a real result |
| `assigned` `running` | attempt `infra_error` or `lost`, `seq = 1`, `retry: infra` | `queued`, `runnable_at = now`, provider excluded |
| `assigned` `running` | same with `seq = 2`, or `retry: never` | `errored` (retries_exhausted; `outcome_unknown` when the attempt was `lost`) |
| `assigned` `running` | attempt `unknown` | `errored` (dispatch_unknown) |
| `assigned` `running` | vendor canceled without a hub request | `errored` (provider_canceled). Not retried: not a proven infrastructure failure |
| any non-terminal | user cancel, or superseded | `canceled` (user / superseded) |

- A cached child never passes before its parents: the cache is consulted only when the leg becomes runnable.
- At most two attempts per leg. The second excludes the first provider unless it is the only eligible one and the class was `transient`. A `lost` attempt (lease expiry or a new worker session) is `transient` (R6-1), so a single worker is reused once it is back.
- Run state, once every leg is terminal: `canceled` if `cancel_reason` is set, even when a leg had already failed; else `failed` if any leg failed; else `errored` if any errored; else `passed`.
- A canceled or superseded leg stays `canceled` whatever its attempt reports later. The late attempt is finalized and billed, writes no cache entry and posts no success.
- A stale result that the lease fence rejects is recorded in `attempts.err_msg`, and the leg carries `outcome_unknown`: the job may have completed its side effects.

### 4.3 Routing: `router.Rank(leg, candidates, now) Decision` (pure, table-tested)

A candidate is a `(provider, platform)` pair. Per provider, take the platforms in `job.requires ∩ Status.Platforms`, drop those that fail quota admission, keep the cheapest weight (unmetered = 0), then the job's list order. Then the hard filters:

| Filter | Rule |
|---|---|
| Capability | os/arch, docker, tags ⊆, and for mapped providers `project/job ∈ Status.Jobs` |
| Trust | `provider.trust ≥ max(project.min_trust, job.min_trust, min_trust of every secret in job.secrets)` |
| Health | `healthy` and `now ≥ cooldown_until`; workers also need `last_seen` within 30s |
| Quota | `used + reserved + est ≤ limit` for the chosen platform when `hard_stop` |
| Source | the provider's `RefNeed` is satisfied, or still satisfiable, for this run (§5.4) |
| Exclusion | not `legs.excluded_provider`; equals `--provider` when pinned |

```
order = sort(candidates, by: over_threshold asc, priority desc, weight asc, hrw desc)
        over_threshold = metered && (used + reserved) / limit ≥ spill_threshold
        hrw            = fnv64a(project \0 job \0 provider_id)       // stable home inside a priority tier
pick  = first c in order with c.free_now
        worker: accepting && live attempts < slots;   hosted: live attempts < max_concurrent
if pick == nil                                                       → wait
if pick != order[0] && pick.metered && now − leg.runnable_at < spill_after   → wait, wake at the deadline
if pick.RefNeed not yet satisfied                                    → request source ensure (§5.4), wait
else ClaimLeg(pick)                                                  // capacity and quota re-checked in the transaction
```

- [R6-12](spread.md) restricts sharded jobs to worker providers. Prefer unmetered workers, then available workers, then rank by fewest live parts of this logical job in this run, then by the normal order. Include successful claims in this pass.
- Sticky until busy, unhealthy or past the quota threshold. The home returns as soon as it is free; spilling never moves it. Spilling onto an unmetered worker never waits.
- `spill_after` runs from `runnable_at`, so a long prerequisite or a retry does not spend the allowance.
- Legs are considered FIFO by `(run.id, leg.id)`. Live attempts include canceled ones still running at the vendor.
- At start the hub seeds each hosted provider's `Status` from config (`runners`, `workflows`) and probes all of them at once, then every 5 minutes and when a cooldown ends. A fresh database routes to hosted providers from the first second. Workers become candidates at their first sync.

### 4.4 Quota ledger and cooldowns

- The ledger is **admission control**, not a spending bound: an admitted job can overrun its estimate. Overage is recorded and shown by `providers`, never hidden.
- `billed = ceil(wall minutes) × weights[os/arch | os]` unless the adapter reports `BilledMinutes`. Unmetered = no `quota` block.
- `est` = duration of the last passed attempt for `(project, job, provider)`, else `min(job timeout, 10m)`, times the weight.
- `ClaimLeg` adds `est` to `reserved_min` of the current period and stores that period in `attempts.reserved_period_start`. `FinalizeAttempt` subtracts it from that same row, once, and adds `billed` to `used_min` of the period containing `finished_at`.
- Rollover is lazy: on access, if `now ≥ period_end`, insert the next row from `reset_day` (1–28, UTC). Old rows stay as history.
- The ledger sees only ciproxy's own usage. `providers --set-used ID=MIN` corrects it by hand.

| Class | Trigger | Cooldown |
|---|---|---|
| `rate_limit` | 429, or 403 with exhausted rate-limit headers | `Retry-After` or the reset header, else 15m |
| `auth` | 401 / 403 | 1h and `healthy = 0` until a probe succeeds |
| `transient` | 5xx, network, reconcile window elapsed | 30s × 2^(n−1), capped at 10m; reset on success |
| `quota` | provider reports exhaustion | until `period_end` |
| `invalid` | 4xx configuration error (missing stub, unknown workflow) | none; the attempt is `infra_error` with the message surfaced |

### 4.5 Result cache

- `input_hash = sha256("v2" ‖ project ‖ job ‖ sha256(canonical effective-job JSON) ‖ scoped_tree)`. The effective job is the whole job object after defaults are merged. `scoped_tree` is the root tree SHA when the job has no path filters, else the sha256 of the `git ls-tree -r -z <commit>` records that match `paths` and miss `paths_ignore`.
- **Computed by the hub** from the pinned commit, with the manifest it read from that commit (I4). The client sends neither a manifest nor a hash, so a stale or wrong client cannot certify anything.
- The selected platform is not in the key: a `requires` list declares its platforms equivalent, and the list is part of the hashed job.
- An entry is written only when all hold: attempt `passed`; `cacheable` (`dedupe: true`, not `retry: never`); the run was not canceled; `artifacts_state` is not `incomplete`; and for a mapped provider the mapping says `equivalent: true`. Without that flag an Xcode Cloud green certifies the remote workflow, not the manifest job.
- `expires_at = created_at + min(retention.cache, retention.logs, retention.artifacts if the job declares artifacts)`. A hit therefore always has its log and artifacts. The janitor deletes expired entries before it deletes the files they point to.
- A cached leg sets `result_attempt_id` to the cached attempt and serves its log and artifacts. `--no-cache` skips the lookup and still writes.

### 4.6 Auto-supersede

Key `(project, branch, target)`. Applied inside `MarkSourceReady`, never at submit, so a run whose upload fails cancels nothing: every active run with the same key and a smaller ID is canceled (`superseded`); if an active run with a larger ID already exists, the arriving run is the one canceled. A replayed `submission_id` reaches neither path. Not applied to detached HEAD, to branches matching `supersede.branches_ignore`, or with `--no-supersede`.

## 5. Transport

### 5.1 Hub HTTP API (JSON; client and worker routes require their respective bearer tokens)

| Route | Caller | Purpose |
|---|---|---|
| `POST /v1/runs` | client | `{submission_id, project, commit, branch, target, flags, title?, description?}` → `{run_id, source: ready\|pending, have:[sha]}`. Idempotent per `submission_id` (a replay keeps the first texts). The hub sets the run's `client` to the `name` of the `hub.clients[]` entry whose token submitted; a body naming it is refused. `400 invalid` for a title over 120 bytes or with a control character, a description over 2000 bytes or with a control character other than `\n`, and, under `hub.require_title`, a missing title. Both texts are redacted (§6.3) before they are stored. Every run DTO carries `title`, `description` and `client`. |
| `PUT /v1/runs/{id}/bundle` | client | Upload. `204` pinned and ready; `409 need_full`; `422 wrong_commit`. Idempotent. |
| `GET /v1/runs/{id}?wait=VERSION` | client | Run, legs, attempts. Held until the version changes, at most 25s. |
| `GET /v1/runs/{id}/legs/{job}/log?attempt=K&offset=N&follow=1` | client | Public log bytes from `N` (§5.5) |
| `GET /v1/runs/{id}/legs/{job}/artifacts[/{path}]` | client | List (`{attempt, artifacts:[{path, size}]}`) or download from `result_attempt_id` |
| `POST /v1/runs/{id}/cancel` | client | Cancel |
| `GET /v1/status`, `POST /v1/providers/{id}/probe`, `POST /v1/providers/{id}/usage` | client | Status (latest 50 runs, queue, providers), probe, ledger adjustment |
| `POST /v1/providers/{id}/disabled`, `POST /v1/providers/{id}/power` | client | Enable or disable routing to a provider, wake or sleep a power-managed worker |
| `POST /v1/worker/sync` | worker | Session, heartbeat, lease states in; assignments and cancels out. Held at most 10s. |
| `GET /v1/leases/{id}/bundle?have=SHA…` | worker | Incremental bundle for the lease's commit |
| `POST /v1/leases/{id}/logs?offset=N[&complete=1]` | worker | Append at raw offset `N`; always answers the acknowledged raw offset. `complete=1` marks the final post: the hub flushes its redactor tail |
| `PUT /v1/leases/{id}/artifacts/{path}` | worker | Upload into the attempt's directory; path confined, size capped |
| `POST /v1/leases/{id}/result` | worker | The typed result of §3.2; idempotent |

A request the hub cuts short because it is stopping answers `503 unavailable`, never an empty `200`. Client tokens have full control. A worker token reaches only the sync route and leases of its own provider ID, and every lease route also requires the current session epoch (`X-Ciproxy-Session`); anything else is `409 stale`. Tokens are compared in constant time. A non-loopback `listen` without TLS is refused unless `insecure_listen: true`. The server never holds a response longer than 25s, and never after its first body byte.

### 5.2 Worker protocol: sessions, fenced leases, recovery

```
→ {"session":7,"boot_id":"<id>","version":"0.1.0","caps":{"os":"linux","arch":"arm64","docker":true,"tags":["rust"],"slots":2},
   "load":{"cpu":0.42,"mem_free_mb":9120,"disk_free_mb":80000,"accepting":true},
   "leases":[{"id":"A1","state":"running","raw_log_offset":18233}]}
← {"session":7,"lease_ttl_s":45,
   "assign":[{"lease_id":"A2","project":"example-app","commit":"<sha>","job":{…},"secrets":{…},"timeout_s":1800}],
   "cancel":["A1"],"unknown":["A9"]}
```

| Concern | Rule |
|---|---|
| Session | A sync with `session: 0` is a hello. Boot IDs are time-sortable; a hello is accepted only when its `boot_id` is greater than the stored one, which increments `session_epoch` and finalizes the previous session's attempts as `lost`. A hello repeating the stored boot ID returns the current session unchanged (its reply was lost). A smaller one is a delayed request from a dead boot and gets `409` with the current boot ID. A live worker that receives `409` kills its jobs and says hello with a new boot ID. One worker process per provider ID. |
| Reply | Always computed from SQLite: unacknowledged attempts for this provider, live attempts with `cancel_requested_at`, and reported lease IDs the hub does not hold (`unknown`, which the worker kills). An assignment is repeated until a sync lists it. One sync is held per session; a newer one releases the older. The claim's commit wakes it at once. |
| Lease | `lease_id = attempt_id`. The hub sets `lease_expires_at = receive time + 60s` for every lease a sync lists **or receives in its reply**, and `claim time + 60s` for one not yet sent. An expired lease is never sent. Expiry timers run on the hub's monotonic clock, so a wall-clock step cannot expire a lease early; the column re-seeds them after a restart. |
| Self-fence (I6) | The worker keeps `deadline = monotonic time when it sent the last successful sync + lease_ttl_s` (45s), which also covers a lease first delivered by that sync's reply; it also fences when the **wall-clock** time since that send reaches `lease_ttl_s`, because the monotonic clock stops while a host sleeps or a VM is paused (either clock first; a wall clock stepping forward only fences early). Only a decoded `200` is a successful sync. At the deadline it kills the job's tree immediately and discards the result. Send time precedes receive time and 45 < 60, so the worker has stopped before the hub can expire the lease and retry elsewhere. |
| Expiry | `ExpireLease` ⇒ attempt `lost` ⇒ retry rule of §4.2. |
| Fencing | Logs, artifacts and results from another session, or for an attempt that is no longer live, get `409` and change nothing. |
| Backpressure | `accepting` is computed on the worker (`cpu < max_cpu`, `mem_free ≥ min_free_mem_mb`, with hysteresis). Slot counting is hub-side. |
| Worker restart | New boot ID, new session. Before syncing, the worker sweeps what its journal `work/leases.json` recorded (§6.4). Jobs are not resumed. |
| Hub restart | Epochs are durable, so workers keep their session. Live worker attempts get `lease_expires_at = now + 60s`. A restart shorter than the worker's 45s is invisible to running jobs; a longer one makes workers fence themselves. |
| Timeout | The worker enforces `timeout_s` on its monotonic clock from process start and reports `timeout`. The hub requests a cancel at `started_at + timeout + 60s` as a backstop. No wall-clock deadline crosses the wire. |

### 5.3 Source intake (bundles) and workspaces

1. `run` resolves the commit, validates the manifest locally for a fast `64`, and submits with a fresh `submission_id`. With `--dirty` it first builds a snapshot commit: a temporary index (`GIT_INDEX_FILE`) seeded from `HEAD` by `read-tree`, then `add -A`, `write-tree`, `commit-tree` with a fixed identity and `HEAD`'s committer date. The snapshot is `HEAD` overlaid with the working tree (tracked changes and untracked, non-ignored files). The real index and the branch are neither read nor written, and an unchanged dirty tree yields the same SHA. Without `--dirty` a dirty worktree is refused.
2. If the hub answers `pending`: `git update-ref refs/ciproxy/tx/<unix_s>-<rand> <sha>`, `git bundle create - <that ref> --not <have ∩ local>`, upload. The ref anchors the snapshot until the hub confirms; refs older than 1h by their name are swept on the next run. On `409 need_full` the client retries once with no `--not`.
3. Hub, under a per-project lock and outside any transaction: size cap, `git bundle verify`, fetch into `refs/ciproxy/incoming/<run-id>`, require that it resolves to exactly `runs.commit_sha` (else `422`), then `update-ref refs/ciproxy/runs/<run-id>` as the pin. Then it reads `.ciproxy.yaml` from the commit, expands the target, computes the hashes and calls `MarkSourceReady`. A manifest error makes the run `errored` (`manifest`).
4. Recovery: at start and on a repeated `PUT`, a `pending` run whose commit already exists is pinned and made ready. A crash between fetch and commit therefore loses nothing. A run `pending` for 10 minutes becomes `errored` (`source_timeout`).
5. Because legs do not exist before `MarkSourceReady`, no worker can hold a lease for a commit the hub cannot serve (I4).
6. Worker, on assignment: `GET bundle?have=<its tips>`, fetch into `work/repos/<project>.git`, check out `work/ws/<project>/<job>/<n>` (a worktree; `n` = lowest free index), apply the `workspace` rule of §2.1. Cache paths inside the workspace are excluded from `clean`; absolute and `~` paths are host-native; in container mode each cache path is a bind mount from `work/cache/<project>/<key>/`, except a `~` path, which has no home inside an image and is skipped (that cache stays cold).

The first transfer of a repository carries its reachable history. [An exact match](source-reuse.md) in a worker’s advertised tips requires that commit locally and transfers only the run ref and an empty pack. A missing prerequisite triggers the usual full retry. Submodules, LFS and shallow transfer are out of scope.

### 5.4 Remote refs for hosted providers

Publication is per run, driven by the provider's `RefNeed`. The scheduler requests it; a source task performs it off the scheduler goroutine and records the facts in `runs.remote_json` (`reachable`, `tip`, `owned`, `push_block`).

| Step | Rule |
|---|---|
| Fetch | `git fetch --no-tags --prune <remote> '+refs/heads/*:refs/remotes/origin/*'` into the hub's bare repo. One fetch feeds the next three steps. |
| `RefReachable` | Satisfied if any `origin` branch outside `_ciproxy/` contains the commit. No push, nothing to clean up. |
| `RefTip` | Satisfied if a user branch tip equals the commit; that branch name is dispatched. The stub's `--expect-sha` guard catches a branch that moved. |
| `RefOwnedTip`, or nothing above matched | Needs a hub-owned ref: requires `ephemeral_refs: true` and a clean preflight. |
| Preflight | Over the blobs introduced by `rev-list --objects <sha> --not <every origin branch outside _ciproxy/>` (another hub's owned refs do not count as published, so their content is scanned again), and the messages of those commits: exact values of every configured secret and provider token; about ten high-signal patterns (PEM and OpenSSH private-key headers, `AKIA…`, `ghp_` / `github_pat_`, `xox[baprs]-`); a filename denylist (`.env`, `*.pem`, `*.p8`, `*.p12`, `id_rsa*`). Scanning blobs covers merges and binaries. More than 200 unpublished commits or 256 MB of new blobs blocks. Override per run: `--skip-preflight`. |
| Push | Insert `remote_refs` (`intent`) first. Then `git push --force-with-lease=<ref>:` (must not exist) of `<sha>:refs/heads/_ciproxy/<run-id>`, credential in `GIT_CONFIG_*` env, never argv or URL. Then `pushed`. A lost reply is settled by `ls-remote`: tip equals the SHA ⇒ `pushed`; absent ⇒ push again; anything else ⇒ `moved`. |
| Blocked | Preflight hit, no opt-in, or a rejected push (ruleset, or a commit touching workflow files without that permission) sets `push_block`. Providers that need the push leave this run's candidates; workers stay. The dispatch token is never widened to make a push pass. |
| Delete | When the run is terminal **and** every attempt of the run is physically terminal **and** artifacts are fetched: `deleting`, then `git push --force-with-lease=<ref>:<sha> <remote> :<ref>`, then `deleted`. A ref that no longer points at `<sha>` becomes `moved` and is left alone (I7). |
| Janitor | At start and hourly, over `remote_refs` rows only: resume `intent` and `deleting`, delete `pushed` rows whose run qualifies. It never lists or sweeps the `_ciproxy/` namespace: another hub may share the remote. |

Operator duties, stated in docs and by `init`: exclude `_ciproxy/**` from every push-triggered workflow and Xcode Cloud start condition; where that cannot be guaranteed, point `remote` (and the provider's repository) at a dedicated CI mirror, or leave `ephemeral_refs` off so unpublished commits stay on workers.

### 5.5 Logs

- One file per attempt, `logs/<attempt>.log`, holding redacted bytes only. Two cursors in `attempts`: `raw_input_offset` (worker bytes accepted) and `public_log_bytes` (file length committed).
- Worker push: the worker spools its own scrubbed output to `work/logs/<lease>.log` and posts chunks at raw offsets, about once a second. The hub feeds its redactor (hub tokens, and the job's secrets again), appends the emitted bytes, `fsync`s, then `AcceptLog` commits both cursors, then answers.
- The acknowledged raw offset excludes bytes the redactor is still holding back as a possible secret prefix. Cut points fall only outside a match, so a fresh redactor started at the cursor produces the same continuation.
- A wrong offset gets `409` with the acknowledged offset; the worker rewinds its spool to it. After a hub restart the file is truncated to `public_log_bytes` and the worker replays from `raw_input_offset`: no gap, no duplicate. The worker's final log post carries `complete=1`, re-sending the bytes the hub held back, and the hub flushes the redactor tail; the result POST then sets `log_complete`. A lease expiry is never moved earlier by a later-computed reply (`SendLease`/`RenewLease` keep the maximum).
- Hosted pull (`LogAfter`): `StreamLogs` writes through the same redactor. Cursors commit once, at the end; a crash truncates to zero and fetches again from the same handle.
- Client read: `?attempt=K&offset=N&follow=1` returns at once if bytes exist, else waits at most 25s. Headers: `X-Ciproxy-Attempt`, `X-Ciproxy-Next-Offset`, `X-Ciproxy-Complete: true|false`, `X-Ciproxy-Latest-Attempt`. `run` loops by offset, and on a retry prints a separator and continues with the new attempt from offset 0.

### 5.6 Artifacts

- Attempt-scoped for life: `artifacts/<attempt>/…`. There is no staging and no rename; the leg's `result_attempt_id` selects the directory, so a partial upload from a lost attempt can never appear in a later attempt's output. The janitor removes directories of attempts no leg or cache entry points to.
- All artifact IO goes through `os.Root` on hub and worker: no path escapes its directory, on write, read or extraction. Symlinks are not collected. Zip extraction rejects absolute paths, `..` and links, and stops at `artifact_max_mb` of expanded bytes or 2000 files.
- `ciproxy-result.json` is consumed by the hub and not listed as a user artifact.

## 6. Security

### 6.1 Trust model

One trusted operator. Every client token is an administrator of the hub; there is no per-user authorization. A worker executes the operator's code with the operator's secrets, so anyone with shell or Docker access to a worker is inside the boundary. Untrusted code (forks, external pull requests) is not supported. Run the worker under a dedicated OS account.

| Zone | Receives |
|---|---|
| `local` > `private-vm` (workers) | Source with full reachable history, and hub-held secrets whose `min_trust` allows the zone |
| `hosted-ci` | Source only for projects that allow it, published only as §5.4 allows. Never a hub-held secret |

### 6.2 Credentials at the point of use

| Credential | Rule |
|---|---|
| Hub-held secrets | Hub → worker inside the sync reply, over the authenticated channel. Never across `Provider`, never on disk at hub or worker. |
| Hosted secrets | Live in the provider's own store. Generated GitHub stubs bind each one only when `inputs.job` is a job that declares it; checkout uses `persist-credentials: false`. |
| Job environment | `execjob` builds it from a fixed base list plus the job's `env` and declared `secrets`. The runner's inherited environment is not passed through, so a secret present in a shared stub never reaches a job that did not declare it. |
| Docker | `-e NAME` with the value in the client environment, never argv. The value is visible in container metadata until `--rm` removes it: inside the declared boundary. |
| Publication vs dispatch | `projects.<p>.remote.token` only fetches and pushes. Provider tokens only dispatch, read and post statuses. |
| HTTP | `provider/httpx.go` attaches a credential only to the provider's API origin. Redirects and signed download URLs on any other origin go through a credential-free client. |
| Persistence | No credential or signed URL in `Handle.Data`; error text passes the hub scrubber before it is stored. |
| Files | Key files must be 0600. |

### 6.3 Scrubbing and its limits

`scrub.Writer` runs at the worker's output pipe and again at the hub's log sink. It replaces each secret value and its base64 and URL-encoded forms with `***`. The hub adds its own provider tokens for every log, hosted output included. A run's title and description pass through the same hub redactor before they are stored (R6-3). Limits, stated in docs: other encodings and transformed values are not caught; values under 6 bytes cannot be configured at all; the preflight is a high-signal filter, not a secret scanner.

### 6.4 Process containment precedes execution

| Platform | Rule |
|---|---|
| Windows | Create the process with `CREATE_SUSPENDED \| CREATE_NEW_PROCESS_GROUP`, assign it to a Job Object with `KILL_ON_JOB_CLOSE`, then resume its thread. If assignment fails the process is terminated unresumed. Cancel is `TerminateJobObject`; a dead worker closes the handle and the tree dies. |
| Unix | `Setpgid`; cancel sends `SIGTERM` to the group, 10s grace, then `SIGKILL`. A lease fence sends `SIGKILL` at once. Linux adds `Pdeathsig`. A process that calls `setsid` escapes; container mode is the answer for strict isolation. |
| Docker | The container is labeled `ciproxy.worker` and `ciproxy.attempt`. Kill is `docker rm -f` by label, repeated until none remain, which also closes a cancel racing creation. |
| Journal and sweep | Before launch the worker journals `{lease, pgid, leader start time, container label}`. At start it removes every container carrying its label, and kills a journaled group only if the group has no leader or the leader's start time matches the journal. A reused numeric ID belonging to an unrelated process is left alone. |

## 7. Adapters

### 7.1 `worker` (one config entry = one provider = one machine; `RefNone`, `LogPush`)

- The hub-side adapter owns the session table, the held syncs and the lease routes. `Dispatch` returns at once with the attempt ID as handle; the assignment is whatever SQLite says is unacknowledged. `Poll` reads the lease row. `Reconcile` returns that same handle. `StreamLogs` is never called.
- It resolves the job's secrets only while composing a sync reply.
- Native: each `run` entry is one script file run by the job shell (`bash -euo pipefail`, `pwsh -NoProfile -File`). Docker: `docker run --rm --label … -v <ws>:/work -w /work -e NAME… <image> sh -ec <script>`.
- `sysload`: Linux `/proc/stat` CPU-time deltas (cgroup v2 `cpu.stat` inside a container) and `/proc/meminfo`; macOS `sysctl`; Windows `GetSystemTimes` and `GlobalMemoryStatusEx`. No gopsutil.

### 7.2 `github-actions` (`RefReachable`, `LogAfter`, `ResultFile`)

- Dispatch: `POST /repos/{o}/{r}/actions/workflows/{file}/dispatches` with `ref = default_branch`, inputs `{attempt, job, sha, runs_on, timeout_min}` and `"return_run_details": true`. `200` returns `{workflow_run_id, run_url, html_url}`, which becomes the handle. `204` (older servers) is an ambiguous outcome and goes to `Reconcile`.
- Reconcile: the stub sets `run-name: ciproxy ${{ inputs.attempt }}`. List `…/workflows/{file}/runs?event=workflow_dispatch&created=>=<CreatedAt − 2m>` and return runs whose `display_title` matches. At most one can.
- The stub definition comes from the default branch; the code under test is `actions/checkout` at `inputs.sha`, which needs only reachability.
- Poll: `GET /actions/runs/{id}` with `If-None-Match` (a 304 does not count against the primary rate limit). `success` → `passed`; `failure` and `timed_out` → `failed` (refined by §3.2); `cancelled` → `canceled`; `startup_failure` → `invalid`.
- Logs: `GET /actions/jobs/{job_id}/logs` (redirects to a blob, fetched credential-free), after completion. Artifacts: `GET /runs/{id}/artifacts`, `archive_download_url`, safe unzip.
- Stub (~60 lines): inputs reach scripts through `env:`, never interpolated into `run:`. `permissions: {contents: read}`. Install mode `release` (pinned version, SHA-256 per platform) or `source@REV` (build a pinned revision; used before the first release exists). One `actions/cache` step from `exec --plan`: `key = ciproxy-<job>-<os>-<arch>-<hash of all entry keys>`, `restore-keys = ciproxy-<job>-<os>-<arch>-`, paths = union of entries, so a lockfile bump restores the previous cache instead of starting cold. `actions/upload-artifact` with `if: always()` uploads the output directory as `ciproxy-<attempt>`.
- Billing: each job rounds up to a whole minute; weights are configuration (**⚠ verify** current multipliers; fallback is the operator's config).
- Commit status (`ghstatus`): `POST /repos/{o}/{r}/statuses/{sha}`, `context: ciproxy/<job>` plus `ciproxy/<target>` for a group, for legs run by any provider, when `--report` or `commit_status` is set. Posted from an outbox (`legs.status_reported`), after the transaction. Success is posted only for `passed`; a canceled leg posts `error`. A 422 (commit not on GitHub) is skipped.
- Gotchas: secondary rate limits arrive as 403 with `retry-after`; wildcard branch rulesets can reject the ephemeral ref (§5.4 "Blocked").

### 7.3 `xcode-cloud` (mapped; `RefOwnedTip`, `LogAfter`, no result file)

- Auth: ES256 JWT with stdlib `crypto/ecdsa`, signature raw `R‖S` (64 bytes, not DER), claims `{iss, iat, exp ≤ 20m, aud: "appstoreconnect-v1"}`, cached 15 minutes.
- Mapping: `workflows: {project/job: {id, equivalent}}`. `Probe` lists products and workflows into `Status.Detail`, which is how the IDs are found.
- Ref indexing lag: after the push, poll `GET /v1/scmRepositories/{id}/gitReferences` for the owned branch, up to `ref_sync_timeout` (3m). Not yet indexed is a `Definite` failure: nothing was created.
- Dispatch: `POST /v1/ciBuildRuns` with relationships `workflow` and `sourceBranchOrTag`. `data.id` is the handle.
- Reconcile: builds of the workflow whose source reference is the owned ref, created since `CreatedAt` (**⚠ verify** the list endpoint's filter and include; fallback `ErrUnsupported` ⇒ `unknown`). The ref is unique per run, so the candidate set is small and the hub's exclusion of known IDs makes it exact.
- Poll: `executionProgress` and `completionStatus`: `SUCCEEDED` → `passed`, `FAILED` → `failed` (exit `1`), `ERRORED` and `SKIPPED` → `infra_error`, `CANCELED` → `canceled`. `ObservedCommit = sourceCommit.commitSha` once populated; it can be empty while pending, and the mismatch rule of §3.1 handles the rest.
- Cancel: no public route. Returns `ErrUnsupported`; the hub keeps polling and bills the minutes.
- Logs and artifacts: build actions → issues (written as log text) and artifacts (`downloadUrl`, fetched credential-free).
- Quota: no usage endpoint. `BilledMinutes` is the sum of action durations.

### 7.4 `codemagic` (`RefTip`, `LogAfter`, `ResultFile`)

- Dispatch: `POST https://api.codemagic.io/builds`, header `x-auth-token`, body `{appId, workflowId, branch, environment: {variables: {CIPROXY_ATTEMPT, CIPROXY_JOB, CIPROXY_SHA}}}` → `buildId`.
- Reconcile: builds for `(appId, workflowId, branch)` started since `CreatedAt` (**⚠ verify** list filters; fallback `ErrUnsupported` ⇒ `unknown`).
- Poll: `GET /builds/{id}`. `finished` → `passed`; `failed` and `timeout` → `failed`; `canceled` → `canceled`; `skipped` → `infra_error`; the rest are queued or running.
- Cancel: `POST /builds/{id}/cancel`; `200` and `208` both mean accepted. Polling continues until terminal.
- Logs and artifacts: step log URLs and `artefacts[].url` from the build payload (**⚠ verify** field names against a fixture), fetched after completion.
- Stub: one generated `codemagic.yaml` workflow per platform; installs the pinned ciproxy, runs `ciproxy exec --expect-sha "$CIPROXY_SHA" --attempt "$CIPROXY_ATTEMPT" "$CIPROXY_JOB"`, publishes the output directory. Codemagic reads its YAML from the **built branch**: a branch without the stub fails as `invalid`.

## 8. v0.2 outline

| Item | Shape |
|---|---|
| `PowerController` (R6-4, implemented) | Optional `power:` block on any `type: worker` entry (`driver: oci \| azure \| command`, `idle_timeout`, `wake_timeout`, `wake_penalty`): wake on demand, stop/deallocate after `idle_timeout`, manual `POST /v1/providers/{id}/power` and `providers --wake/--sleep`. Additive: no v0.1 type changes. |
| `circleci`, `azure-devops`, `gitlab` | One package each under the unchanged `Provider`. GitLab job traces support ranges, so `LogLive`. |
| Other | Embedded dashboard, metrics, poll-based triggers, billing reconciliation, in-flight attach, operator adoption of an `unknown` attempt. |

### 8.1 External plugin protocol (draft; implemented in v0.2 once the built-in adapters pass `providertest`)

| Aspect | Rule |
|---|---|
| Invocation | `command... <op>`, `op ∈ probe, dispatch, reconcile, poll, logs, cancel, artifacts`. One process per operation, no plugin state. |
| stdin | One JSON line: `{"v":1,"op":…,"config":{…},"request":{…},"handle":{…}}`. `config` is the provider's own config block with its secret refs resolved, and nothing else from the hub. |
| stdout | NDJSON: `{"type":"log","data":…}` (`logs`), `{"type":"artifact","name":…,"path":…}` (`artifacts`), then exactly one `{"type":"result","ok":…}` line carrying the Go struct or `{"error":{"class","definite","message","retry_after_s"}}`. |
| Declared statics | Config gives `trust` (capped at `hosted-ci`), `ref` (default `owned_tip`), `logs` (default `after`), `result_file` (default `false`). |
| Containment | Artifact paths must resolve inside `CIPROXY_ARTIFACT_DIR`. Timeouts per op, then the process tree is killed through `contain`. A timeout during `dispatch` is ambiguous and goes through `reconcile` like any adapter. |
| Trust statement | A plugin runs as the hub's OS user and is as trusted as the hub binary. |

### 8.2 Management dashboard (R6-11)

Open `/ui/` on the hub and sign in with a token from `hub.clients`. `GET /ui` redirects to `/ui/`. The HTML, CSS and JavaScript modules are public, embedded in the hub binary, and contain no API data. The browser calls the existing client API at the hub's origin. It keeps the token in tab session storage, sends it in the `Authorization` header, and clears it on sign-out or a rejected token. No cookies or server-side login session are used.

The dashboard shows the queue, providers and the latest 50 runs from `GET /v1/status`. A known run ID opens its legs and attempts directly, even outside that list. Logs poll the existing leg log endpoint using an explicit attempt and byte offset. Artifact downloads use authenticated fetch. Cancel, enable, disable, probe, wake and sleep use the existing client routes. Client tokens have the same administrator privileges as in the CLI.

UI responses set `Content-Security-Policy` with `default-src 'self'`, `base-uri 'none'`, `form-action 'none'` and `frame-ancestors 'none'`. Scripts and styles are external same-origin assets. Responses also set `X-Content-Type-Options: nosniff` and `Referrer-Policy: no-referrer`. The dashboard renders all API text as data and never inserts it as HTML.

## 9. Explicit v0.1 non-goals (watchdog guardrails)

| Area | Not in v0.1 |
|---|---|
| Infrastructure | Kubernetes, Postgres, brokers, multi-hub or HA, an in-process worker inside the hub |
| Wire | WebSocket, gRPC, protobuf, any inbound connection to a worker, any callback from hosted CI to the hub |
| Triggers | Webhook receiver, PR or push watchers, cron. A run exists only because `ciproxy run` submitted it |
| Manifest | Matrix expansion, conditionals, includes or templates, services, per-step containers, artifact hand-off between jobs |
| Routing | Learned or cost-optimizing schedulers, headroom balancing, priorities between runs, preemption, per-job spill settings |
| Cache | Remote or cross-machine build-cache sync, in-flight dedupe of identical legs |
| Git | Submodules, LFS, shallow or partial transfer, SHA-256 repositories, go-git, hidden-ref transport |
| Security | Sandboxing untrusted code, per-user RBAC, OIDC, sending hub-held secrets to hosted providers, full secret-scanner parity |
| Providers | `external` runner, `PowerController`, `azure-vm`, `circleci`, `azure-devops`, `gitlab`, Check Runs, billing-API reconciliation, adoption of `unknown` attempts |
| Product | Metrics endpoint, notifications, auto-update, service installers (docs show unit files only). The management dashboard was approved in R6-11 (§8.2) |
| Worker | Resuming a job across a worker restart, more than one platform or process per worker ID, remote shell access |

## 10. Residual risks and owner decisions

| # | Item | Handling |
|---|---|---|
| R1 | A vendor creates a build after the 2-minute reconcile window | Only `retry: infra` jobs can be affected; cost is minutes. Documented. |
| R2 | The two `⚠ verify` list endpoints cannot isolate one build | Adapter returns `ErrUnsupported`; the attempt becomes `unknown`. Safe, at the price of operator attention. |
| R3 | Xcode Cloud ref indexing exceeds 3 minutes | `ref_sync_timeout` is configuration; proven only by a live smoke. |
| R4 | `setsid` escapes on Unix native jobs; Docker metadata shows env values | Declared boundary (§6.1); container mode and a dedicated account are the mitigations. |
| R5 | A hub restart longer than 45s kills running worker jobs | Safe direction of I6. They retry under the normal rule. |
| R6 | An owned `_ciproxy/<run-id>` ref can be left on the remote, at the recorded commit, in two narrow races (a janitor pass racing a source task; a push left running across a hub crash landing after the janitor settled the row as `moved`) | Never a deletion of anything not owned (I7 holds); the leftover is visible and removable by the operator. |
| R7 | Code running at the hub origin can read the dashboard's tab-scoped bearer token | Treat the hub origin as part of the trusted control plane (§8.2). Keep unrelated applications off that origin and use HTTPS for remote browser access. |
| O1 | Module path and organization, release signing | Defaults pinned above; the owner may change them before the first public release. |
