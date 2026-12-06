# ciproxy

**Write your CI once. Run it on your own machines first, spill over to hosted CI when you need to, and never re-run unchanged code.**

[![License](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](LICENSE)
[![Go](https://img.shields.io/badge/go-1.26+-00ADD8.svg)](go.mod)
[![CGO](https://img.shields.io/badge/CGO__ENABLED-0-brightgreen.svg)](Makefile)
[![Platforms](https://img.shields.io/badge/platforms-linux%20%7C%20macos%20%7C%20windows-lightgrey.svg)](docs/architecture.md)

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

- **Write once, run anywhere:** One `.ciproxy.yaml` manifest drives local runs (`ciproxy exec`), self-hosted workers (`ciproxy worker`), containers, and hosted CI stubs (`ciproxy init --stub`).
- **Own hardware first, smart spillover:** Priority tiers, stateless sticky routing (rendezvous hashing), and automatic spillover to GitHub Actions, Xcode Cloud, or Codemagic when workers are busy — guarded by per-provider monthly minute quotas and hard stops.
- **Content-addressed caching:** Cache keys are computed by the hub from the effective job definition and scoped git tree (`paths` / `paths_ignore`). Docs-only edits or unchanged subtrees return an instant cached green without running a worker.
- **Test before you push (`--dirty`):** Run unpushed commits or uncommitted working-tree snapshots via incremental git bundles — your branch, index, and working files are never modified.
- **Crash-safe, single-binary control plane:** Pure Go (`CGO_ENABLED=0`) with only four direct dependencies and embedded SQLite (WAL mode). No Redis, no Postgres, no message broker.
- **Real process containment everywhere:** Process groups on Linux/macOS, suspended-start Windows Job Objects (`KILL_ON_JOB_CLOSE`), and label-tracked Docker containers — timeouts and cancels clean up the entire process tree.
- **Built for humans and coding agents:** Live streaming logs, deterministic exit codes, machine-readable `--json`, `--detach` / `--attach`, artifact retrieval (`--out`), and GitHub commit status reporting (`--report`).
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
git clone <repository-url> && cd ciproxy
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

> **Tip — run sitting in `QUEUE`?** Workers automatically pause intake when a machine is under heavy load (default: 1-minute load average > `0.85` per CPU or < `2048 MB` free memory). Run `ciproxy providers` to see if a worker is `NOT accepting`, or tune `max_cpu` / `min_free_mem_mb` in [`docs/config.md`](docs/config.md#load-thresholds-a-worker-that-has-stopped-accepting).

### 5. Watch caching kick in

Run `ciproxy run fast` a second time:

```text
ciproxy: run 01m8421fanv8xej52vgn8y78ad submitted (ready, commit 7798c9f973eb)
replace this with your build and test commands
ciproxy: run 01m8421fanv8xej52vgn8y78ad passed (exit 0)
  fast  passed (cached)  exit 0
```

Nothing ran — the hub matched the job's content hash and replayed the stored output. Use `--no-cache` to force a fresh run.

### Open the management dashboard

Open `/ui/` at the hub address and sign in with your **client token**. With the local quickstart, the `client.token` field in the generated config points to the token file. The dashboard shows recent runs, the queue, providers, live logs and artifacts. Use it to cancel active runs or to probe, enable, disable, wake or sleep providers.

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
| Management dashboard and browser authentication | [Quickstart](#open-the-management-dashboard) · [Design](docs/DESIGN.md#82-management-dashboard-r6-11) |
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

Before opening a pull request:
- Read [`AGENTS.md`](AGENTS.md) and [`docs/DESIGN.md`](docs/DESIGN.md) for the project's architecture invariants and dependency policy (four direct dependencies, `CGO_ENABLED=0`).
- Run `make check` and ensure `scripts/check-hygiene.sh` passes cleanly.

---

## Maintainer & Contributors

Created and maintained by **[@SaadoGit](https://github.com/SaadoGit)**.

If you'd like to help shape `v0.2` (external plugin protocol, additional hosted providers, live field testing), open an issue or pull request — early contributors are very welcome.

---

## License

Licensed under the **Apache License 2.0**. See [`LICENSE`](LICENSE) for details.
