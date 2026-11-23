# ciproxy

ciproxy is a multi-provider CI router and control plane. You write a job once in a `.ciproxy.yaml` at the top of your
repository; one small hub decides where it runs: on machines you own (workers), or on hosted CI such as GitHub Actions,
Xcode Cloud or Codemagic. Every place runs the job through the same executor, so it behaves the same everywhere, and a
result that already passed for the same content is returned from a cache instead of being run again. It is a single static
Go binary (`CGO_ENABLED=0`) for Linux, macOS and Windows, built for one developer and their coding agents.

**Status: v0.1, not yet released.** The commands described here exist and are tested. No release archive has been published,
so install from source (below). The three hosted providers have been tested against recorded fakes of the vendors' APIs
only; a live smoke test with real accounts has not been run, and each provider page lists what is unverified. ciproxy is
cross-built for Linux, macOS and Windows (amd64 and arm64 where they exist), but the quickstart below has been run on
macOS only.

## Install

You need **Go 1.26 or newer**, **git 2.30 or newer** on the `PATH`, and `bash` (Unix) for job scripts.

From a checkout:

```sh
git clone <the ciproxy repository URL> && cd ciproxy
make build                         # writes bin/ciproxy
export PATH="$PWD/bin:$PATH"
```

or straight from the module (`<rev>` is a commit SHA or a tag; this needs the repository to be reachable at that module
path):

```sh
go install github.com/ciproxy/ciproxy/cmd/ciproxy@<rev>
```

Check it:

```sh
ciproxy version
```

A binary built this way reports the version `dev`. Once a release is published, its archives will be the preferred way to
install; there is none yet.

## Quickstart: a green `ciproxy run fast` in five minutes

This puts a hub and one worker on your machine, then runs one job through them. ciproxy keeps its files in `~/.ciproxy`
(its *config home*). If you would rather not use that, `export CIPROXY_HOME=/some/empty/directory` first, in every terminal
below.

```sh
mkdir demo && cd demo && git init -b main   # or: cd an existing repository with at least one commit
```

**1. Write the manifest.** Inside the repository:

```sh
ciproxy init
git add .ciproxy.yaml && git commit -m "Add ciproxy manifest"
```

```
wrote /…/demo/.ciproxy.yaml (project demo)
next: edit the job, commit it, then `ciproxy run fast`
```

`init` writes a skeleton with one job named `fast` that only prints a line; you replace its `run` entries with your build
and tests. The project name is taken from the directory name.

**2. Create a local setup (once per machine):**

```sh
ciproxy init --local
```

```
wrote /…/config.yaml
wrote /…/secrets/client.token and /…/secrets/worker.token (mode 0600; the tokens are not shown)
next: `ciproxy hub`, then `ciproxy worker`, then `ciproxy run <job>`
```

This writes a `config.yaml` for a hub on `127.0.0.1:7878`, one worker called `local` and a client, with freshly generated
tokens in files only you can read. It never overwrites existing files.

**3. Start the hub** in a terminal of its own:

```sh
ciproxy hub
```

```
ciproxy hub listening on 127.0.0.1:7878
```

**4. Start the worker** in a second terminal:

```sh
ciproxy worker
```

```
ciproxy worker local: syncing with http://127.0.0.1:7878
```

**5. Run the job** from the repository, in a third terminal:

```sh
ciproxy run fast
```

```
ciproxy: run 01m8421ez93scm9cx4sq04bnkx submitted (pending, commit 7798c9f973eb)
replace this with your build and test commands
ciproxy: run 01m8421ez93scm9cx4sq04bnkx passed (exit 0)
  fast  passed  exit 0  local
```

The line without a prefix is the job's own output; the `ciproxy:` lines go to stderr. The exit code of `ciproxy run` is
`0`. Look at the whole picture with:

```sh
ciproxy status
```

```
RUNS
  01m8421ez93scm9cx4sq04bnkx  demo/fast  passed  main  Nov 23 11:18:12
QUEUE
PROVIDERS
  local  worker  local  prio 100  healthy  live 0  unmetered  worker macos/arm64 seen Nov 23 11:18:12
```

**If the run just sits there** (`ciproxy status` shows it under QUEUE), the worker has stopped accepting new jobs because the
machine is busy: by default it holds back from a 1-minute load average of 0.85 per CPU, or under 2 GiB of free memory.
Confirm with `ciproxy providers --probe local` (it prints `accepting false`); the run starts by itself when the load drops.
See [the worker block](docs/config.md#load-thresholds-a-worker-that-has-stopped-accepting).

### What happens on a cache hit

Run the same thing again:

```sh
ciproxy run fast
```

```
ciproxy: run 01m8421fanv8xej52vgn8y78ad submitted (ready, commit 7798c9f973eb)
replace this with your build and test commands
ciproxy: run 01m8421fanv8xej52vgn8y78ad passed (exit 0)
  fast  passed (cached)  exit 0
```

Nothing ran. The hub found a previous green for the same **content**: the same effective job and the same files (the tree,
or just the files the job's `paths` select), so it answered from the cache and replayed the stored log. A change to a file
the job does not list in `paths`, or a commit that touches only a commit message, hits the same way. `--no-cache` skips the
lookup (the new result is still stored). What a cached green certifies is spelled out in
[`docs/manifest.md`](docs/manifest.md#what-a-cached-green-certifies).

### Uncommitted changes: `--dirty`

`ciproxy run` runs a **commit**. With uncommitted changes it refuses rather than run something other than what you see:

```
ciproxy run: the working tree has uncommitted changes: commit them, or pass --dirty to run a snapshot of them
```

`--dirty` runs a snapshot instead: `HEAD` overlaid with your working tree (tracked changes and untracked files that are not
ignored). Your index, your branch and your files are not touched, and an unchanged dirty tree always gives the same snapshot,
so it caches like any other commit.

```sh
ciproxy run fast --dirty
```

### For scripts and agents: `--json`

`--json` sends the log to stderr and prints one JSON object on stdout when the run ends:

```sh
ciproxy run fast --json 2>/dev/null
```

```json
{"run_id":"01m841a2hw5s9ftvex4cvzvfpg","state":"passed","exit_code":0,"legs":[{"job":"fast","state":"passed","reason":"cached","exit_code":0,"provider":"","attempts":0,"external_url":"","cached_from":"01m840z03k5ah0ydt3jmsxrd3z","artifacts":[]}]}
```

`exit_code` is the process exit code, and `state` tells a job's own exit code from one of ciproxy's own (a job may legitimately
exit `70`). `ciproxy status [run-id] --json` and `ciproxy providers --json` print JSON too.

### Other things you will want

```sh
ciproxy run fast --out ./results      # download the job's artifacts into ./results/fast/
ciproxy run fast --detach             # submit, upload, print the run id, return
ciproxy run --attach <run-id>         # follow an existing run again (never cancels it)
ciproxy run all                       # a group: every job of it (and what they `after`), each log line prefixed [job]
ciproxy status --watch                # print again whenever something changes
ciproxy cancel <run-id>
ciproxy exec fast                     # run one job here with the same executor, no hub
```

`Ctrl-C` during `ciproxy run` cancels the run if this invocation submitted it (unless `--detach`).

## Exit codes

`ciproxy run` exits with:

| Code | Meaning |
|---|---|
| `0` | The run passed (a cached green included). |
| the job's own code | A single job failed: its exit code (`1` if it cannot be known or is out of range). |
| `1` | A group failed, or a job ended in failure through a prerequisite. |
| `64` | Usage, manifest or configuration error: a bad flag, an unknown job, a dirty tree without `--dirty`, an invalid `.ciproxy.yaml`, a missing or rejected token, an unknown run. |
| `69` | The hub is unreachable (retried for 20 seconds first). |
| `70` | Infrastructure: a leg errored, the outcome is unknown, or an artifact could not be retrieved. |
| `75` | No eligible provider within `queue_timeout`. |
| `79` | The run was canceled or superseded by a newer run of the same branch and target. |
| `130` | Interrupted. |

`status`, `cancel` and `providers` use `0` for success and the same `64`, `69` and `70` for their failures. `ciproxy exec`
exits with the job's code, `86` when the checkout is not the `--expect-sha` commit, `124` on a timeout, `130` when
interrupted, `64` for a usage or manifest error and `70` when the executor itself failed. `ciproxy hub` exits `64` for bad
flags or configuration and `1` when it stops on an error; `ciproxy worker` exits `0` after a graceful stop, `64` for a
configuration error and `1` on an error.

## Where to go next

| You want to | Read |
|---|---|
| Describe real jobs: platforms, caches, containers, secrets, groups | [`docs/manifest.md`](docs/manifest.md) |
| Configure the hub, providers, quotas, secrets and workers | [`docs/config.md`](docs/config.md) |
| Add a machine as a worker | [`docs/providers/worker.md`](docs/providers/worker.md) |
| Spill to hosted CI | [GitHub Actions](docs/providers/github-actions.md), [Xcode Cloud](docs/providers/xcode-cloud.md), [Codemagic](docs/providers/codemagic.md) |
| Run the hub and workers as services | [`docs/service/`](docs/service/README.md) |
| Understand how it works and what survives a restart | [`docs/architecture.md`](docs/architecture.md) |
| Know what it does and does not protect | [`docs/security.md`](docs/security.md) |
| Read the full reference design | [`docs/DESIGN.md`](docs/DESIGN.md), [`docs/IMPLEMENTATION_PLAN.md`](docs/IMPLEMENTATION_PLAN.md) |

## Trust model in one paragraph

ciproxy has one trusted operator. Every client token is an administrator of the hub. A worker runs your repository's code
with your secrets, so anyone with a shell or Docker access to a worker is inside the boundary: run workers under a dedicated
account. Untrusted code (forks, external pull requests) is not supported. Log scrubbing catches the configured secrets and
their base64 and URL-encoded forms, **not** other encodings, and the check before a commit is published to your remote is a
high-signal filter, not a secret scanner. Details in [`docs/security.md`](docs/security.md).

## Develop

```sh
make check   # gofmt, go vet on three OSes, tests, five-target cross-build, hygiene script
make gate    # check, plus the end-to-end and security suites
make build   # bin/ciproxy
```

## License

Apache License 2.0. See [`LICENSE`](LICENSE).
