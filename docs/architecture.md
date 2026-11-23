# Architecture

This is the plain-language tour of how ciproxy works. [`DESIGN.md`](DESIGN.md) is the reference for every schema, state
and contract; [`security.md`](security.md) covers the trust boundaries.

## The idea

You write a job once, in `.ciproxy.yaml`. When you run it, **one small hub** decides where it executes: on a machine you
own (a *worker*), or on hosted CI (GitHub Actions, Xcode Cloud, Codemagic). Every place runs the job through the **same
executor** (`ciproxy exec`), so a job behaves the same wherever it lands. If the same content already passed, the hub hands
back that result without running anything.

## The three roles

```
ciproxy run ───HTTP──▶ ┌──────────── hub ────────────┐ ──HTTPS──▶ GitHub Actions / Xcode Cloud / Codemagic
(laptop, agent)        │ API · scheduler · router    │ ──git────▶ your SCM remote (only when you opt in)
                       │ SQLite · bare repos · files │
ciproxy worker ─HTTP─▶ └─────────────────────────────┘
(outbound long-poll)
hosted runner: generated stub → `ciproxy exec <job>` → ciproxy-result.json   (never calls the hub)
```

| Role | Command | What it is |
|---|---|---|
| **Hub** | `ciproxy hub` | The one stateful process: a SQLite database, bare git repositories, log and artifact files, and the scheduler. It is the only thing that decides. It dials *out* to hosted CI, so it can sit behind NAT. |
| **Worker** | `ciproxy worker` | An executor daemon on a machine you own. It **dials the hub** and long-polls for work, so it needs no inbound port. It runs native or in Docker. |
| **Client** | `ciproxy run`, `status`, `cancel`, `providers` | Short-lived commands that talk to the hub over HTTP. A laptop, a script or a coding agent. |

A hosted runner is not a role of its own: the hub dispatches a generated stub there, the stub runs `ciproxy exec`, and
the hub reads what it uploaded. **Hosted jobs never call the hub back.** There is no webhook receiver and no inbound
connection to a worker.

ciproxy never reacts to a push by itself. A run exists only because `ciproxy run` submitted it.

## The flow of a run

1. **Submit.** `ciproxy run fast` resolves the commit (`HEAD`, or with `--dirty` a snapshot commit of your working tree),
   reads the manifest from that commit and checks it locally, so a mistake exits `64` before anything is sent. It posts
   `{project, commit, branch, target, flags}` with a fresh submission ID. A repeated submission returns the same run.
2. **Bundle.** The hub answers `ready` if it already has the commit, else `pending` plus the commits it holds. The client
   sends a `git bundle` of only what is missing. The hub verifies it, fetches it, checks it resolves to *exactly* the
   promised commit, and **pins** it under `refs/ciproxy/runs/<run-id>`.
3. **Plan.** Only now does the hub read `.ciproxy.yaml` from the pinned commit itself, expand the target into legs (jobs,
   with `after` prerequisites), compute each leg's input hash, and create the legs. Until then no leg exists, so no
   worker can be handed a commit the hub cannot serve. Auto-supersede is applied at this point.
4. **Cache.** When a leg becomes runnable (all its `after` legs passed), the hub looks up its input hash. A hit makes the
   leg `passed (cached)` and serves the earlier attempt's log and artifacts. No provider is involved.
5. **Route.** Otherwise the scheduler ranks the providers that pass the hard filters (platform, Docker, tags, trust,
   health, quota, source, exclusion) and **claims** the best free one in one transaction. The scheduler only ranks and claims;
   it never does network, git or provider IO.
6. **Lease or dispatch.**
   - *Worker:* the claim creates a lease. The worker's held sync request is answered at once with the assignment and any
     hub-held secrets the job declares. The worker fetches an incremental bundle for the lease, checks out a workspace,
     runs the job under process containment and **pushes its log** to the hub every second or so.
   - *Hosted:* an attempt goroutine on the hub publishes the source if the provider needs it (see below), dispatches the
     stub or workflow, then polls until the vendor's run is finished, and afterwards pulls logs and artifacts.
7. **Logs and artifacts.** Logs are redacted on the way in, at the worker and again at the hub, and stored as one file per
   attempt. Artifacts are stored per attempt. A client follows the log by offset, so a dropped connection resumes with no
   gap and no repeat.
8. **Result.** The attempt ends `passed`, `failed` or `infra_error`/`lost`. The leg follows: a real failure is final; a proven
   infrastructure failure is retried once (`retry: infra`) on another provider. When every leg is terminal the run is
   `passed`, `failed`, `errored` or `canceled`, and the client exits with the code in the [README](../README.md#exit-codes).
9. **Cache write.** A passed, cacheable, complete attempt becomes a cache entry for its input hash.

### How hosted providers get the source

Hosted CI clones from your SCM remote, not from the hub, so the commit has to exist there. The provider says what it needs:

| Need | Used by | What the hub does |
|---|---|---|
| nothing | worker | Nothing: the source arrives as a bundle. |
| *reachable* | GitHub Actions | If a branch on the remote already contains the commit, nothing is pushed. |
| *tip* | Codemagic | If a branch tip equals the commit, that branch is built. |
| *owned tip* | Xcode Cloud, or the cases above not met | Needs a hub-owned branch `_ciproxy/<run-id>`, pushed only with `ephemeral_refs: true` and a clean preflight scan. |

When a provider needs a push that is not allowed or is blocked, it simply leaves that run's candidates; workers still serve
the run. The hub deletes only refs it recorded creating, and only while they still point at the commit it recorded. See the
[operator duties](config.md#operator-duties-for-ephemeral-refs): ciproxy cannot stop *your* push-triggered CI from reacting
to the `_ciproxy/**` branch.

## The invariants in plain words

These are the design's promises; each one has tests behind it, and breaking one is a design change.

| # | In plain words |
|---|---|
| I1 | Every change of state is one named database transaction that checks the state it expects. Nothing slow (network, git, files) happens inside one. |
| I2 | The scheduler decides and claims; it never talks to a provider, git or the network, so it can never stall behind a slow vendor. |
| I3 | A leg has at most one live attempt, and an attempt is finalized and billed exactly once, however often something retries. |
| I4 | A commit is never leased, dispatched or served from the cache until the hub has pinned and read it **itself**. The client sends no manifest and no hash to trust. |
| I5 | A job is never re-run just to get its output back, and never dispatched again while an earlier dispatch is unresolved. An ambiguous dispatch ends as `unknown`, for you to look at, rather than risking a double run. |
| I6 | A worker stops a job before the hub is allowed to give that leg to anyone else. The worker stops itself at 45 seconds without a successful sync; the hub waits 60. |
| I7 | The hub deletes only remote branches it recorded creating, and only while they still point at the recorded commit. |
| I8 | A credential goes only to its own origin. It never appears in a command line, URL, handle, error, log or the database. |

## Where state lives

| What | Where | Survives a restart? |
|---|---|---|
| Runs, legs, attempts, cache entries, quota ledger, provider health, workers, owned remote refs | the hub's `ciproxy.db` (SQLite, WAL) | Yes |
| Pinned commits and mirrors of your repositories | the hub's `repos/<project>.git` | Yes |
| Logs, artifacts | the hub's `logs/`, `artifacts/` (until retention) | Yes |
| Held worker syncs, long-poll waiters, one goroutine per live attempt, scheduler timers | hub memory | No, rebuilt at start from the database |
| Mirrors, checkouts, caches, the log spool | the worker's `work/` directory | Yes |
| The lease journal (process groups and container labels) | the worker's `work/leases.json` | Yes, used to clean up |
| Client token, hub URL | the client's config home or environment | n/a |

Workers and clients keep **no job state**; nothing but the hub's database is the record of a run. Only the hub holds hub-held
secrets, and it hands them to a worker inside the sync reply, never to disk.

## What survives a restart

| Event | What happens |
|---|---|
| **Client interrupted** (`Ctrl-C`) | If this invocation submitted the run without `--detach`, the first interrupt cancels it (exit `130`); a second ends the process. `--detach` and `--attach` never cancel. `ciproxy run --attach RUN` follows an existing run again. |
| **Hub restarts** | Runs, legs and attempts are intact. The hub resumes polling each live hosted attempt on its saved handle, settles a dispatch that was in flight, and finishes pinning any commit that was mid-upload. Live worker attempts get a fresh 60-second lease. **A restart shorter than the worker's 45 seconds is invisible to running jobs; a longer one makes workers kill their jobs** (the safe direction of I6), and those attempts are retried under the normal rule. Clients retry for up to 20 seconds. |
| **Worker restarts** | It starts a new session. Jobs it was running are **not resumed**; their attempts end `lost` and are retried on any provider, the same machine included. Before syncing, it kills process groups and removes Docker containers its journal recorded, taking care not to touch an unrelated process that reused a process ID. |
| **Hub is down** | A worker's jobs keep running until the 45-second fence, then stop. Hosted runs carry on at the vendor; their results are collected when the hub is back, as long as the vendor still has them. |
| **A vendor run outlives its attempt** | A cancel is requested, but the hub keeps polling until the vendor run is physically over, so capacity and minutes stay accounted. Xcode Cloud has no cancel route: the build runs and bills. |

## Package map

| Package | Role |
|---|---|
| `cmd/ciproxy`, `internal/cli` | One file per subcommand. |
| `internal/manifest`, `internal/config` | Parse and validate the two YAML files; the effective job and its hash; secret references. |
| `internal/store`, `internal/fsstore` | The only code that touches SQLite; log and artifact files. |
| `internal/hub` | HTTP API, scheduler, attempt runner, source intake, remote refs, janitor. |
| `internal/router`, `internal/quota` | Pure ranking and admission: no IO, no clock. |
| `internal/provider/…` | The `Provider` interface and the four adapters (`worker`, `githubactions`, `xcodecloud`, `codemagic`). |
| `internal/workerd`, `internal/workspace`, `internal/execjob`, `internal/contain` | The worker: sync loop, checkouts, the one executor, process and container containment. |
| `internal/gitx`, `internal/scrub`, `internal/secretscan`, `internal/sysload`, `internal/ghstatus`, `internal/stubs` | Git, log redaction, the preflight scan, host load, GitHub commit statuses, the hosted stub generator. |

Four direct dependencies: `modernc.org/sqlite`, `go.yaml.in/yaml/v3`, `github.com/bmatcuk/doublestar/v4`,
`golang.org/x/sys`. ciproxy shells out to `git` (2.30 or newer; 2.31 when a project's `remote.token` is set) and `docker`.
