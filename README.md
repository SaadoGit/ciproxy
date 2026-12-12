# ciproxy

**Write your CI once. Run it on your own machines first, spill over to hosted CI when you need to, and never re-run unchanged code.**

[![License](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](LICENSE)
[![Go](https://img.shields.io/badge/go-1.26+-00ADD8.svg)](go.mod)
[![CGO](https://img.shields.io/badge/CGO__ENABLED-0-brightgreen.svg)](Makefile)
[![Platforms](https://img.shields.io/badge/platforms-linux%20%7C%20macos%20%7C%20windows-lightgrey.svg)](docs/architecture.md)

<p align="center"><img alt="ciproxy runs a test job on a local worker, then runs it again: nothing changed, so the second run is an instant cached pass" src="docs/images/demo.gif" width="900"></p>

---

## What is ciproxy — and why does it exist?

Most developers and small teams sit on a mix of compute: a MacBook or desktop on their desk, maybe a spare Linux box or Windows PC on the network, plus monthly free/paid minutes on **GitHub Actions**, **Xcode Cloud**, or **Codemagic**.

Using all of them today is painful:
- Every CI provider forces you to rewrite your build steps in its own YAML dialect.
- Testing a fix means pushing noisy `wip: fix ci` commits and waiting in cloud queues while your own hardware sits idle.
- Docs-only or unrelated changes still burn hosted CI minutes.
- Coding agents running tests and builds in parallel need one fast, deterministic command (`ciproxy run fast --json`) instead of scraping web UIs or contending unpredictably on a single laptop.

**`ciproxy`** solves this with a single static Go binary (`CGO_ENABLED=0`, zero external broker or database):

1. You define your jobs **once** in a `.ciproxy.yaml` at the root of your repo.
2. One lightweight **hub** (backed by embedded SQLite) schedules jobs across your own **workers** and **hosted CI providers**.
3. Every target executes your job through the exact same **`ciproxy exec`** runner — so a job behaves identically on your Mac, a Linux VM, a Windows machine, inside Docker, or in a hosted CI stub.

```text
                       ciproxy run fast [--dirty] [--json]
                                       │
                                       ▼
                        ┌─────────────────────────────┐
                        │         ciproxy hub         │
                        │  SQLite · Router · Quotas   │
                        │  Content Cache · Log Store  │
                        └──────┬───────────────┬──────┘
                               │               │
             own hardware first│               │spillover (quota-aware)
                               ▼               ▼
                  ┌───────────────────┐ ┌─────────────────────────┐
                  │  ciproxy workers  │ │   Hosted CI Providers   │
                  │ macOS · Linux ·   │ │ GitHub Actions          │
                  │ Windows · Docker  │ │ Xcode Cloud · Codemagic │
                  └─────────┬─────────┘ └────────────┬────────────┘
                            └───────────┬────────────┘
                                        ▼
                            same `ciproxy exec` runner
```

---

## Features

- **[Distributed tests](docs/manifest.md#distributed-tests)** — Set `shards: 3` to run three parts of a test job across available workers. One run tracks their logs, artifacts and combined outcome.
- **Write once, run anywhere:** One `.ciproxy.yaml` manifest drives local runs (`ciproxy exec`), self-hosted workers (`ciproxy worker`), containers, and hosted CI stubs (`ciproxy init --stub`).
- **Own hardware first, smart spillover:** Priority tiers, stateless sticky routing (rendezvous hashing), and automatic spillover to GitHub Actions, Xcode Cloud, or Codemagic when workers are busy — guarded by per-provider monthly minute quotas and hard stops.
- **Content-addressed caching:** Cache keys are computed by the hub from the effective job definition and scoped git tree (`paths` / `paths_ignore`). Docs-only edits or unchanged subtrees return an instant cached green without running a worker.
- **Test before you push (`--dirty`):** Run unpushed commits or uncommitted working-tree snapshots via incremental git bundles — your branch, index, and working files are never modified.
- **Crash-safe, single-binary control plane:** Pure Go (`CGO_ENABLED=0`) with only four direct dependencies and embedded SQLite (WAL mode). No Redis, no Postgres, no message broker.
- **Real process containment everywhere:** Process groups on Linux/macOS, suspended-start Windows Job Objects (`KILL_ON_JOB_CLOSE`), and label-tracked Docker containers — timeouts and cancels clean up the entire process tree.
- **Built for humans and coding agents:** Live streaming logs, deterministic exit codes, machine-readable `--json`, `--detach` / `--attach`, artifact retrieval (`--out`), and GitHub commit status reporting (`--report`).
- **Management dashboard built in:** The hub serves a web UI at `/ui/` (light and dark, phone-friendly) for runs, live logs, artifacts and providers. It ships inside the binary, needs no extra service, and uses the same client token as the CLI. See [Management Dashboard](#management-dashboard).
- **Security-conscious by default:** Allowlisted job environment variables, multi-form secret scrubbing (raw, base64, URL-encoded), origin-pinned HTTP clients, `os.Root`-confined artifact extraction, and preflight checks before pushing ephemeral `_ciproxy/*` refs.

---

## Project Status

**v0.1.0** — Complete, end-to-end tested control plane, CLI, worker daemon, and hosted adapters.

- **Verified natively in CI:** Linux (`amd64`, `arm64`), macOS (`arm64`), and Windows (`amd64`) test suites and five-target cross-builds (`darwin/amd64` cross-built) pass cleanly.
- **Hosted providers:** GitHub Actions, Xcode Cloud, and Codemagic adapters pass the shared conformance suite (`providertest`) against recorded vendor fakes; live smokes against real vendor accounts are the next step (each provider guide under `docs/providers/` lists what is verified vs. unverified).

---

## Installation

### From a release archive (recommended)

Download the tarball for your OS/architecture and `SHA256SUMS` from the **Releases** page, verify the checksum, and place `ciproxy` on your `PATH`:

```sh
shasum -a 256 -c SHA256SUMS --ignore-missing
tar -xzf ciproxy_0.1.0_<os>_<arch>.tar.gz
./ciproxy version
```

### From source

Requires **Go 1.26+**, **git 2.30+** on `PATH`, and `bash` (Unix) for job scripts:

```sh
git clone https://github.com/SaadoGit/ciproxy.git && cd ciproxy
make build                   # builds bin/ciproxy (CGO_ENABLED=0)
export PATH="$PWD/bin:$PATH"
ciproxy version
```

---

## Quickstart: Green Run in 5 Minutes

This runs a hub and one worker on your machine, then executes a job through them. By default, ciproxy stores state in `~/.ciproxy` (set `export CIPROXY_HOME=/some/empty/dir` in each terminal to keep it isolated).

```sh
mkdir demo && cd demo && git init -b main   # or use any existing git repo with a commit
```

### 1. Initialize a manifest in your repo

```sh
ciproxy init
git add .ciproxy.yaml && git commit -m "Add ciproxy manifest"
```

This creates a starter `.ciproxy.yaml` with a `fast` job (swap its `run` steps for your real build/test commands).

### 2. Bootstrap local hub + worker config (once per machine)

```sh
ciproxy init --local
```

This creates `config.yaml` (hub on `127.0.0.1:7878`, one worker named `local`, and client settings) plus `0600` token files in `secrets/`. It never overwrites existing files.

### 3. Start the hub and worker

In terminal 1:

```sh
ciproxy hub
# ciproxy hub listening on 127.0.0.1:7878
```

In terminal 2:

```sh
ciproxy worker
# ciproxy worker local: syncing with http://127.0.0.1:7878
```

### 4. Run your job

In terminal 3 (inside your repo):

```sh
ciproxy run fast
```

```text
ciproxy: run 01m8421ez93scm9cx4sq04bnkx submitted (pending, commit 7798c9f973eb)
replace this with your build and test commands
ciproxy: run 01m8421ez93scm9cx4sq04bnkx passed (exit 0)
  fast  passed  exit 0  local
```

Job stdout goes to stdout; `ciproxy:` status lines go to stderr. Check the fleet anytime:

```sh
ciproxy status
```

> **Tip — run sitting in `QUEUE`?** Workers automatically pause intake when a machine is under heavy load (default: CPU at or above `0.85` of the machine's capacity, or less than `2048 MB` free memory; Linux and Windows measure CPU busy time since the last sample, macOS the 1-minute load average per CPU). Run `ciproxy providers` to see if a worker is `NOT accepting`, or tune `max_cpu` / `min_free_mem_mb` in [`docs/config.md`](docs/config.md#load-thresholds-a-worker-that-has-stopped-accepting).

### 5. Watch caching kick in

Run `ciproxy run fast` a second time:

```text
ciproxy: run 01m8421fanv8xej52vgn8y78ad submitted (ready, commit 7798c9f973eb)
replace this with your build and test commands
ciproxy: run 01m8421fanv8xej52vgn8y78ad passed (exit 0)
  fast  passed (cached)  exit 0
```

Nothing ran — the hub matched the job's content hash and replayed the stored output. Use `--no-cache` to force a fresh run.

### 6. Open the dashboard

With the hub from step 3 still running, open <http://127.0.0.1:7878/ui/> and sign in with your client token. The [next section](#management-dashboard) covers it in full.

---

## Management Dashboard

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/dashboard/overview-dark.png">
  <img alt="The ciproxy management dashboard: provider health, active runs, the scheduling queue and recent runs" src="docs/images/dashboard/overview-light.png">
</picture>

The hub serves a management dashboard at **`/ui/`**. It is built into the `ciproxy` binary: no Node, no separate web server, nothing to install. It shows everything `ciproxy status`, `ciproxy providers` and `ciproxy run --attach` show, and lets you act on it.

### Sign in (local hub)

1. Start the hub (`ciproxy hub`) as in the [Quickstart](#quickstart-green-run-in-5-minutes).
2. Copy your client token. `ciproxy init --local` wrote it to `secrets/client.token` under your ciproxy home (`~/.ciproxy` unless you set `CIPROXY_HOME`); `client.token` in `config.yaml` points to it:

   ```sh
   cat ~/.ciproxy/secrets/client.token | pbcopy      # macOS
   cat ~/.ciproxy/secrets/client.token | xclip -sel c # Linux
   Get-Content $HOME\.ciproxy\secrets\client.token | Set-Clipboard  # Windows PowerShell
   ```

3. Open <http://127.0.0.1:7878/ui/> (or whatever `hub.listen` is set to), paste the token and select **Sign in**.

<p align="center"><img alt="Dashboard sign-in screen" src="docs/images/dashboard/sign-in-light.png" width="520"></p>

The token lives only in that browser tab (`sessionStorage`): closing the tab or selecting **Sign out** forgets it. No cookies are set. Any client token in the hub's `hub.clients` works, so you can give a teammate or another machine its own token and revoke it on its own.

### Sign in (remote hub)

The hub listens on `127.0.0.1` by default and speaks plain HTTP, so do not open its port to the internet. Reach a hub on another machine one of two ways:

- **SSH tunnel** (simplest): `ssh -N -L 7878:127.0.0.1:7878 you@hub.example.internal`, then open <http://127.0.0.1:7878/ui/> locally.
- **A private network** (VPN or a tailnet): set `hub.listen` to that interface's address and open `http://hub.example.internal:7878/ui/`.

Then sign in with a client token from that hub's `secrets/` directory.

### What you can do

| Page | Shows | Actions |
|---|---|---|
| **Overview** | Healthy and enabled providers, active runs, queued jobs, recent runs, the scheduling queue | — |
| **Runs** | The latest 50 runs; search by title, project, branch or run ID | Open any run by ID |
| **Run** | Summary, jobs and their DAG order, every attempt with provider, state, timing and billed minutes, live job log, artifacts | Cancel an active run, switch log attempt, download artifacts |
| **Providers** | Each worker and hosted provider: platforms, priority, live attempts, intake, CPU, memory, disk, Docker, power state, monthly quota | Add a machine or cloud VM, generate hosted CI setup, remove a runtime provider, probe, disable or enable, wake or sleep |

Logs of a running job update live (polling, about once a second), the theme follows your system (with a toggle), and every page works at phone width.

| Live run | Providers |
|---|---|
| <picture><source media="(prefers-color-scheme: dark)" srcset="docs/images/dashboard/run-live-dark.png"><img alt="A running job with its live log" src="docs/images/dashboard/run-live-light.png"></picture> | <picture><source media="(prefers-color-scheme: dark)" srcset="docs/images/dashboard/providers-dark.png"><img alt="Provider cards with health, capacity and power controls" src="docs/images/dashboard/providers-light.png"></picture> |
| **Runs** | **On a phone** |
| <picture><source media="(prefers-color-scheme: dark)" srcset="docs/images/dashboard/runs-dark.png"><img alt="The runs list with search" src="docs/images/dashboard/runs-light.png"></picture> | <p align="center"><img alt="A run's details on a phone" src="docs/images/dashboard/phone-run-detail.png" width="300"></p> |

### Add a machine

1. Open **Providers → Add provider → Machine (worker)**. Enter an ID such as `mac-2`, choose its trust and priority, and select **Register provider**.
2. Select the worker's OS and architecture, and enter a hub URL the worker can reach. A loopback address only works on the hub machine. Keep the dialog open so you can copy the one-time token when prompted.
3. Copy the setup command and run it on the new machine as the worker account. When it prompts for the token, copy the token from the dialog and paste it into the terminal. The command downloads ciproxy, saves the worker configuration and starts the worker. The dialog shows **Connected** after its first check-in.
4. To keep the worker running in the background, use the [service setup](docs/service/README.md). To revoke its token and remove it from routing, select **Remove** on its provider card once its jobs finish.

The hub can supply its own binary for a matching OS and architecture. For other targets, stage a matching binary in the hub's config home at `binaries/ciproxy-<os>-<arch>`. Use `darwin` for macOS.

| Add provider | Worker setup |
|---|---|
| <img alt="Add provider dialog with machine, cloud VM and hosted CI choices" src="docs/images/dashboard/onboarding-light.png"> | <img alt="Worker setup in dark mode with a placeholder for the one-time token" src="docs/images/dashboard/onboarding-dark.png"> |

For hosted CI, the wizard generates a configuration snippet and the remaining setup steps. Add the entry to `config.yaml` and restart the hub.

**Security.** Every dashboard action goes through the same authenticated `/v1` API as the CLI, so a client token is a hub administrator either way ([Trust Model](#trust-model)). Pages are served with a strict Content-Security-Policy, no inline scripts, and job names, branch names and log lines are always rendered as text. Details: [DESIGN §8.2](docs/DESIGN.md#82-management-dashboard-r6-11) and reconciliation entry R6-11 in [`docs/reconciliation.md`](docs/reconciliation.md).

---

## Everyday Commands

```sh
ciproxy run fast --dirty              # snapshot uncommitted changes without touching git state
ciproxy run fast --json 2>/dev/null   # machine-readable summary for scripts & coding agents
ciproxy run fast --out ./results      # fetch job artifacts into ./results/fast/
ciproxy run fast --detach             # submit and return the run ID immediately
ciproxy run --attach <run-id>         # re-attach to follow logs (never cancels on Ctrl-C)
ciproxy run all                       # run a job group (DAG), logs prefixed with [job]
ciproxy status --watch                # live status view
ciproxy providers --probe             # inspect worker health, slots, and quotas
ciproxy cancel <run-id>               # cancel an active run
ciproxy exec fast                     # run locally with the exact same executor, no hub
ciproxy init --stub github-actions    # generate minimal hosted CI stub workflows
```

### Exit Codes (`ciproxy run`)

| Code | Meaning |
|---|---|
| `0` | Passed (including cached greens) |
| Job's exit code | Single job failed (`1` if unknown/out of range) |
| `1` | Job group failed, or prerequisite failed |
| `64` | Usage, manifest, config, or auth error (e.g., dirty tree without `--dirty`) |
| `69` | Hub unreachable (after 20s retry window) |
| `70` | Infrastructure error, unknown outcome, or artifact download failure |
| `75` | No eligible provider within `queue_timeout` |
| `79` | Run canceled or superseded by a newer run on the same branch & target |
| `130` | Interrupted (`Ctrl-C`) |

---

## Documentation

| Topic | Document |
|---|---|
| Manifest syntax: jobs, DAGs, `paths`, caches, containers, secrets | [`docs/manifest.md`](docs/manifest.md) |
| Hub, client, worker, quota, and provider configuration | [`docs/config.md`](docs/config.md) |
| Management dashboard and browser authentication | [Management Dashboard](#management-dashboard) · [Design](docs/DESIGN.md#82-management-dashboard-r6-11) |
| Adding remote machines as workers | [`docs/providers/worker.md`](docs/providers/worker.md) |
| Hosted spillover guides | [GitHub Actions](docs/providers/github-actions.md) · [Xcode Cloud](docs/providers/xcode-cloud.md) · [Codemagic](docs/providers/codemagic.md) |
| Running hub & workers as background services | [`docs/service/`](docs/service/README.md) (systemd, launchd, Windows Task Scheduler) |
| Architecture, state machine, crash recovery | [`docs/architecture.md`](docs/architecture.md) |
| Threat model & security boundaries | [`docs/security.md`](docs/security.md) |
| Full technical design & implementation plan | [`docs/DESIGN.md`](docs/DESIGN.md) · [`docs/IMPLEMENTATION_PLAN.md`](docs/IMPLEMENTATION_PLAN.md) |

---

## Trust Model

`ciproxy` is designed for **one trusted operator** (and their machines/agents). Every client token is a hub administrator, and workers execute repository code with configured secrets — run workers under a dedicated OS user account, and do not point `ciproxy` at untrusted forks or external pull requests. Log scrubbing catches configured secrets (plus base64 and URL-encoded forms), and remote-ref preflight is a high-signal filter rather than an exhaustive DLP scanner. Full boundaries and verified security claims live in [`docs/security.md`](docs/security.md).

---

## Contributing & Development

Contributions, bug reports, platform testing, and new provider adapters are welcome!

```sh
make check   # gofmt, go vet (linux/darwin/windows), unit tests, 5-target cross-build, hygiene
make gate    # full check + tagged e2e and security suites
make build   # build bin/ciproxy
```

Read [`CONTRIBUTING.md`](CONTRIBUTING.md) before opening a pull request: it covers how changes are reviewed, the dependency and scope rules, and what to run. Report security problems privately as described in [`SECURITY.md`](SECURITY.md), never in a public issue.

---

## Maintainer & Contributors

Created and maintained by **[@SaadoGit](https://github.com/SaadoGit)**.

If you'd like to help shape `v0.2` (external plugin protocol, additional hosted providers, live field testing), open an issue or pull request — early contributors are very welcome.

---

## License

Licensed under the **Apache License 2.0**. See [`LICENSE`](LICENSE) for details.
