# The configuration: `config.yaml`

`config.yaml` holds everything that is about **your accounts and machines** rather than your repository: who may talk to
the hub, which providers exist, how much each may spend, which secrets a job may be given. The repository's
[manifest](manifest.md) never names any of it. Everything below is checked against `internal/config`.

A tracked template with every block is [`ciproxy.example.yaml`](../ciproxy.example.yaml).

## The config home

`ciproxy` keeps its files in the **config home**: `$CIPROXY_HOME` when set, otherwise `~/.ciproxy`.

```
<home>/
  config.yaml          this file
  secrets/             what `ciproxy init --local` writes (mode 0600)
  ciproxy.db           the hub's SQLite database (the hub only)
  repos/<project>.git  the hub's bare repositories
  logs/<attempt>.log   redacted logs
  artifacts/<attempt>/ collected artifacts
  work/                the worker's work directory (the worker only; see work_dir)
```

`ciproxy hub` and `ciproxy worker` read `<home>/config.yaml` unless you pass `--config PATH`. The client commands (`run`,
`status`, `cancel`, `providers`) always read `<home>/config.yaml` and use only its `client:` block.

One `config.yaml` can serve a hub and a worker on the same machine (this is what `init --local` writes), or each machine
can have its own file: the hub's holds `hub`, `providers`, `projects`, `secrets` …; a worker machine's holds only `worker:`;
a laptop's holds only `client:`.

## Rules of the file

- **Strict.** An unknown key at any depth is an error. An empty file is valid and means all defaults.
- **Every problem is reported at once**, each with its field path (`providers[mac-1].token: required`).
- **Defaults are applied before the file is read**, so an explicit `0` is visible to validation and refused where zero is
  not allowed, rather than silently replaced.
- A configuration validates **without its secrets present**: values behind `env:`, `file:` and `cmd:` are looked up only
  when something needs them.
- **Durations** are Go durations with an optional leading whole-day count: `60s`, `30m`, `14d`, `1d12h`. (The manifest does
  not accept `d`.)

## Environment overrides

| Variable | Effect |
|---|---|
| `CIPROXY_HOME` | The config home. |
| `CIPROXY_HUB_URL` | Overrides `client.hub`. |
| `CIPROXY_TOKEN` | Overrides `client.token` (as `env:CIPROXY_TOKEN`). |
| `CIPROXY_RUN_TITLE` | The title of every `ciproxy run` that has no `--title` (one line, at most 120 bytes). Set it once per agent session to say what its runs are for. |
| `CIPROXY_RUN_DESCRIPTION` | The description of every `ciproxy run` that has no `--description` (at most 2000 bytes, newlines allowed). |

**The client works without a `config.yaml`**: with `CIPROXY_TOKEN` set it talks to `CIPROXY_HUB_URL`, defaulting to
`http://127.0.0.1:7878`. Without the file and without `CIPROXY_TOKEN` it exits `64` and suggests `ciproxy init --local`.

## Secret references

Every credential in the file (tokens, keys, `secrets.*.source`) is a **reference**, never the value itself. A literal value
is refused, and the error never echoes what you wrote.

| Form | Value |
|---|---|
| `env:NAME` | The environment variable `NAME` (trimmed). Unset or empty is an error. |
| `file:PATH` | The file's content, trimmed. `PATH` is relative to the config home unless absolute. **The file must not be accessible by group or others** (mode `0600` or stricter); a looser mode is refused with the mode in the message. On Windows the mode check is skipped, because access there is governed by ACLs: protect the file with them. |
| `cmd:COMMAND` | Standard output of `COMMAND`, run by `sh -c` (`cmd /C` on Windows), trimmed, with a 30-second limit. Standard error is discarded and the command line is not echoed in errors. This is the bridge to an OS keychain without CGO, for example `cmd:security find-generic-password -s example-hub -w` on macOS. |

**The 6-byte floor.** A resolved value shorter than **6 bytes** is refused: every credential is scrubbed from logs, and a
value that short cannot be scrubbed without mangling ordinary text. Generate long random tokens (`init --local` writes 32
hex characters).

Where each reference is resolved: client, worker, provider and `remote` tokens when the process that uses them starts; a
`secrets:` entry **both when `ciproxy hub` starts** (an unresolvable or too-short value stops it) **and again when a job
that declares it is leased**, so a `file:` or `cmd:` value changed later is picked up, and refused then if it is invalid.

## `client`

Read by `run`, `status`, `cancel` and `providers`.

| Key | Type | Default | Rule |
|---|---|---|---|
| `hub` | URL | `http://127.0.0.1:7878` | `http://` or `https://`, with a host. |
| `token` | secret ref | none | One of the hub's `clients[].token` values. Required to use the client, unless `CIPROXY_TOKEN` is set. |
| `ca` | path | none | A PEM file that is trusted for the hub's certificate (a private CA or a self-signed hub). Relative to the config home. A file with no PEM certificate is an error. |

The client retries a transport failure or a `503 unavailable` (the hub is stopping) for up to 20 seconds, then reports the
hub as unreachable (exit `69`).

`ciproxy run --title TEXT --description TEXT` says what a run is for, and `status` shows the title next to the run. A
flag that is absent falls back to `CIPROXY_RUN_TITLE` / `CIPROXY_RUN_DESCRIPTION`; a flag given empty still wins. The
title is one line of at most 120 bytes, the description at most 2000 bytes with newlines allowed; any other control
character is refused (exit `64`). The hub redacts both texts like a log before it stores them, and records which
`hub.clients[]` entry submitted the run. The texts never change the job hash or the cache.

## `hub`

| Key | Type | Default | Rule |
|---|---|---|---|
| `listen` | `host:port` | `127.0.0.1:7878` | Valid port. **A non-loopback address, including an empty host such as `:7878`, is refused unless `tls` is set or `insecure_listen: true`.** `localhost`, `127.0.0.0/8` and `::1` are loopback. |
| `clients` | list | none | Each entry: `name` (required, unique) and `token` (secret ref, required). Every client is an **administrator** of the hub: there is no per-user authorization. |
| `tls` | map | none | `cert` and `key` paths, **set together or not at all**. Used as written (a relative path is relative to the hub's working directory, not the config home). The key file must be mode `0600`; the hub refuses to start otherwise. |
| `insecure_listen` | boolean | `false` | Allows a non-loopback listen without TLS. Use it only on a network you fully trust (for example, a private overlay). Tokens then travel in clear text. |
| `require_title` | boolean | `false` | Refuses a submission without a title (`400 invalid`; `ciproxy run` exits `64` naming `--title`). Every run records the `name` of the client whose token submitted it, whatever this is set to. |

With `tls` set the hub serves HTTPS. Point `client.hub` and `worker.hub` at an `https://` URL and, for a private
certificate authority, give `client.ca` / `worker.ca`.

The hub answers `GET /healthz` with `ok` and **no authentication**, which is what a service manager or load balancer can
probe. Every other route needs a bearer token.

## `routing`

| Key | Type | Default | Rule |
|---|---|---|---|
| `spill_threshold` | number | `0.85` | In `(0, 1]`. A metered provider whose used + reserved minutes reach this fraction of its limit sorts behind the others. |
| `spill_after` | duration | `60s` | How long a job waits for its preferred *metered* provider before spilling onto another. Counted from the moment the job became runnable. Spilling onto an unmetered worker never waits. |
| `queue_timeout` | duration | `30m` | Positive. **Counts only while no provider passes the filters** (platform, docker, tags, trust, health, quota, source, exclusion): then the job ends `errored (no_provider)` and `run` exits `75`. A provider that is merely busy, or a worker that has stopped accepting (see [`worker`](#worker)), keeps the job waiting without a time limit. |

Routing is a pure function of the configuration and the provider state: highest priority first, then platform weight,
then a stable per-job home inside a priority tier (a rendezvous hash), so a job keeps going to the same machine until it
is busy, unhealthy or past its quota threshold.

## `retention`

How long each kind of data is kept. The hub's janitor runs at start and hourly.

| Key | Default | Rule |
|---|---|---|
| `logs` | `14d` | Positive. |
| `artifacts` | `7d` | Positive. |
| `runs` | `90d` | Positive. A run with a live attempt is never deleted. |
| `cache` | `14d` | Positive. A cache entry also expires with its log and, when the job declares artifacts, its artifacts. |

## `limits`

| Key | Default | Rule |
|---|---|---|
| `bundle_max_mb` | `2048` | Positive. The largest source bundle the hub accepts. |
| `artifact_max_mb` | `500` | Positive. The cap on the artifacts of one attempt, on upload and on extraction (also 2000 files). |

## `secrets`

Hub-held values that a job may be given by listing the name under `jobs.<job>.secrets` in the manifest.

```yaml
secrets:
  NUGET_KEY: {source: env:NUGET_KEY, min_trust: local}
```

| Key | Default | Rule |
|---|---|---|
| *name* (the map key) | | A valid environment variable name: it is the variable the job sees. |
| `source` | none, required | A secret reference. |
| `min_trust` | `local` | The lowest trust zone that may receive the value. |

A hub-held secret is delivered to a worker inside the authenticated sync reply, held in memory only, and **never sent to
a hosted provider**. Hosted jobs get secrets from the provider's own secret store (see the
[provider pages](providers/github-actions.md)). A job whose `secrets` name is not defined here fails the run with a
`manifest` error.

## `projects`

Per-project policy, keyed by the manifest's `project` name (`[a-z0-9-]+`).

```yaml
projects:
  example-app:
    min_trust: hosted-ci
    remote:
      url: https://github.com/example-org/example-app.git
      token: env:CIPROXY_PUSH_TOKEN
      ephemeral_refs: true
    commit_status: {provider: gha}
```

| Key | Default | Rule |
|---|---|---|
| `min_trust` | `hosted-ci` | The floor for every job of the project. A job runs only where the provider's trust is at least the highest of this, the job's `requires.min_trust` and the `min_trust` of each secret it declares. |
| `remote.url` | none | The repository hosted providers read. **No credentials in the URL** (the token goes in `remote.token`). Required as soon as any other `remote` key is set. |
| `remote.token` | none | Secret ref; required when `remote.url` is set. A **publication** credential: contents read and write on this repository only, used to fetch heads and to push and delete `_ciproxy/<run-id>` refs. It is never the same credential as a provider's dispatch token. |
| `remote.ephemeral_refs` | `false` | Allow the hub to publish unpublished commits to `_ciproxy/<run-id>` branches so hosted providers can build them. **Read the [operator duties](#operator-duties-for-ephemeral-refs) first.** |
| `commit_status.provider` | none | A configured `github-actions` provider whose token reports `ciproxy/<job>` commit statuses for runs of this project (also enabled per run by `run --report`). |

### Operator duties for ephemeral refs

With `ephemeral_refs: true`, ciproxy pushes the commit under test to a branch named `_ciproxy/<run-id>` on your remote, so
that Xcode Cloud (and Codemagic, when no branch tip matches) can build it, and deletes the branch when the run is over.
**That push is visible to every push-triggered automation of the repository.** You must do one of:

1. **Exclude `_ciproxy/**` from every push trigger.** For GitHub Actions workflows other than the generated stub:
   `on.push.branches-ignore: ['_ciproxy/**']`. For Codemagic: exclude it from every start condition. For Xcode Cloud:
   exclude it from every branch-change start condition of the mapped repository. Where the CI system cannot express an
   exclusion, use option 2.
2. **Point `remote.url` (and the provider's repository) at a dedicated CI mirror** that has no triggers except ciproxy's.
3. **Leave `ephemeral_refs` off.** Unpublished commits then stay on your own workers; a hosted provider can still build any
   commit that is already reachable from a pushed branch (GitHub Actions) or is a pushed branch tip (Codemagic).

Before any push the hub scans the new objects (blobs and commit messages) for the exact values of every configured secret and
provider token, a handful of high-signal patterns (private-key headers, AWS, GitHub and Slack token shapes) and filenames such
as `.env`, `*.pem`, `*.p8`, `*.p12`, `id_rsa*`; a hit blocks publication (hosted providers that need it leave that run's
candidates and workers still serve it). More than 200 unpublished commits or 256 MB of new objects also blocks.
`run --skip-preflight` overrides the scan for one run. **The scan is a high-signal filter, not a secret scanner**: it will not
find a secret it has no pattern for. See [Security](security.md).

## `providers`

A list. Every entry has:

| Key | Default | Rule |
|---|---|---|
| `id` | none, required | `[a-z0-9-]+`, unique. |
| `type` | none, required | `worker`, `github-actions`, `xcode-cloud` or `codemagic`. `external` is reserved and refused with "external providers arrive in v0.2". |
| `trust` | worker: **required**; hosted: `hosted-ci` | `hosted-ci`, `private-vm` or `local`. A hosted type above `hosted-ci` is an error (not clamped). |
| `priority` | `0` | Higher is tried first. |
| `quota` | none (unmetered) | See below. Hosted providers. |

### Trust and priority

**Trust is configuration, never self-reported.** A worker cannot claim a higher zone than the entry you wrote, which is why
`trust` has no default for a worker.

| Zone | Receives |
|---|---|
| `local` | Source with its full reachable history, and hub-held secrets whose `min_trust` allows it. Highest: your own machines. |
| `private-vm` | The same, for machines you control but trust less (a shared VM, a cloud instance). |
| `hosted-ci` | Source only as the ephemeral-ref rules allow, and **never a hub-held secret**. |

`priority` orders providers inside the hard filters. Spread work by giving your own machines a higher priority than your
hosted CI allowance.

### `type: worker`

| Key | Rule |
|---|---|
| `token` | Secret ref, required. The credential that machine's `ciproxy worker` presents. **Each worker entry needs its own distinct value**; two entries with the same token make the hub refuse to start. A worker token reaches only the worker routes of its own provider ID. |

One entry is one provider is **one machine** (one process per worker ID).

### `type: github-actions`

| Key | Default | Rule |
|---|---|---|
| `token` | none, required | Secret ref. Dispatch, read and commit-status credential. See [token scopes](providers/github-actions.md#token). |
| `max_concurrent` | `2` | At least `1`. |
| `projects` | none | Map: manifest project name → `{repo: owner/name, workflow: file, default_branch: branch}`; all three required, `repo` must contain exactly one `/`. |
| `runners` | none | Map `"os/arch"` → runner label (`linux/amd64: ubuntu-24.04`). Platforms are `os/arch` with `macos`, not `darwin`. Without an entry, a platform cannot be dispatched. |
| `quota` | none | See below. |

### `type: xcode-cloud`

| Key | Default | Rule |
|---|---|---|
| `key_id`, `issuer_id`, `private_key` | none, required | Secret refs. The `.p8` private key belongs behind `file:` (mode `0600`). |
| `workflows` | none | Map `"project/job"` → `{id: <workflow id>, equivalent: bool}`. `id` required. The provider serves **only** the jobs listed. |
| `ref_sync_timeout` | `3m` | Positive. How long to wait for App Store Connect to index the pushed branch. |
| `quota` | none | See below. |

### `type: codemagic`

| Key | Default | Rule |
|---|---|---|
| `token` | none, required | Secret ref. |
| `projects` | none | Map: manifest project name → `{app_id: <id>, workflows: {"os/arch": <workflow id>}}`. `app_id` required; workflow keys are `os/arch` (`macos/arm64`). |
| `quota` | none | See below. |

### `quota`

A hosted provider's monthly allowance. Omit it for an unmetered provider.

| Key | Rule |
|---|---|
| `monthly_minutes` | Positive. |
| `reset_day` | 1 to 28 (UTC). |
| `hard_stop` | Boolean. When true, a job is not admitted if used + reserved + estimate would exceed the limit. |
| `weights` | Map `"os"` or `"os/arch"` → non-negative multiplier of minutes (for example `linux: 1, macos: 10`). Weights are **your configuration**: ciproxy does not know a vendor's current rates. |

The ledger is **admission control, not a spending bound**. It sees only ciproxy's own usage; an admitted job can overrun
its estimate. Overage is recorded and shown by `ciproxy providers`. Correct the ledger by hand with
`ciproxy providers --set-used ID=MINUTES`.

## `worker`

Read by `ciproxy worker` on **that machine only**.

```yaml
worker:
  id: mac-1
  hub: https://hub.example.internal:7878
  token: env:CIPROXY_WORKER_TOKEN
  slots: 2
  tags: [xcode, docker]
  work_dir: work
  max_cpu: 0.85
  min_free_mem_mb: 2048
```

| Key | Default | Rule |
|---|---|---|
| `id` | none, required | The `id` of the `type: worker` entry in the hub's `providers`. |
| `hub` | none, required | `http://` or `https://` URL of the hub. |
| `token` | none, required | Secret ref: the same value as that provider entry's `token`. |
| `ca` | none | PEM file trusted for the hub's certificate; relative to the config home. |
| `slots` | `1` | At least `1`. How many jobs run at once. The hub does the slot counting. |
| `tags` | none | Labels a job can require with `requires.tags` (`xcode`, `android-sdk` …). |
| `work_dir` | `work` | Relative to the config home unless absolute. Holds mirrors, checkouts, caches, the log spool and the lease journal. |
| `max_cpu` | `0.85` | In `(0, 1]`; `1` turns the CPU check off. The CPU load fraction from which the worker **stops accepting new jobs**: on Linux, the busy fraction of CPU time since the previous sample (from `/proc/stat`, or inside a container from cgroup v2 `cpu.stat` divided by the container's CPU limit); on Windows, the busy fraction of CPU time; on macOS, the 1-minute load average divided by the number of CPUs. Never above 1. Linux and Windows react within one sample, so a short burst can pause intake briefly. |
| `min_free_mem_mb` | `2048` | Not negative. Free memory below which the worker stops accepting. |
| `max_work_gb` | `0` (off) | GiB cap on `work/ws` + `work/cache` (on a Windows worker, plus its cache volumes); the janitor evicts idle worktrees, then the oldest cache keys, to stay under it. |
| `min_free_disk_gb` | `0` (off) | Free-disk floor of the `work_dir` volume. Under it the worker stops accepting (`disk low`) and accepts again at 1.25 × the floor; the janitor evicts worktrees, then the oldest cache keys, then prunes Docker images, until free space reaches that resume level. Space held by other programs (another project's Docker volumes, a leaked container) is not the janitor's to free. |

### Load thresholds: a worker that has stopped accepting

Every sync the worker reports its load, and it computes `accepting` itself, with hysteresis:

- it stops accepting when the CPU fraction is **at or above `max_cpu`**, or free memory is **below `min_free_mem_mb`**;
- it accepts again only when the CPU fraction is **below 90% of `max_cpu`** and free memory is **at least 25% above**
  `min_free_mem_mb`.

Jobs already running are not touched. **New runs simply stay `queued`**: a worker that is up but not accepting is neither
an error nor a `no_provider` (see `queue_timeout`), so a run can wait with no message and no time limit while the machine is
busy. To see it:

```sh
ciproxy status                     # the run is `queued`, listed under QUEUE
ciproxy providers --probe mac-1    # prints "accepting false" (or true) among the probe lines
ciproxy providers --json           # worker.load: {cpu, mem_free_mb, disk_free_mb, accepting}
```

The plain `providers` table shows `NOT accepting (cpu …, mem free … MB)` for such a worker. On a shared or busy machine
either set `max_cpu: 1` (no CPU limit) or lower `min_free_mem_mb`, then restart the worker. A busy
development laptop at a 1-minute load above 0.85 per core, which is common during builds, will hold new runs until the load
falls.

Docker jobs need the `docker` CLI on the worker's `PATH` and a running daemon; the worker probes it about once a minute and
advertises `docker` only while it answers. The worker never fails closed for native jobs when Docker is absent.

When the daemon runs containers for another platform than the host's — Docker Desktop's Linux engine on Windows, or
Colima on a Mac — the worker also offers that platform (`worker windows/amd64 +linux/amd64 (docker)` in
`ciproxy providers`), to **container jobs only**: a job with `requires: {os: linux, arch: amd64}` and a `container:`
block can run on a Windows worker, a native Linux job never does. Nothing to configure: the worker reads the daemon's
platform with the Docker probe. To keep such a worker off Linux jobs, switch its Docker engine off or to Windows
containers.

## What `ciproxy init --local` writes

```yaml
client:
  hub: http://127.0.0.1:7878
  token: file:secrets/client.token
hub:
  listen: 127.0.0.1:7878
  clients: [{name: local, token: "file:secrets/client.token"}]
providers:
  - {id: local, type: worker, trust: local, priority: 100, token: "file:secrets/worker.token"}
worker:
  {id: local, hub: "http://127.0.0.1:7878", token: "file:secrets/worker.token", slots: 1}
```

plus `secrets/client.token` and `secrets/worker.token` (32 random hex characters each, mode `0600`, never printed). It
**never overwrites**: if the config or either token file exists, it stops and tells you to move it away.
