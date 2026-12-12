# The manifest: `.ciproxy.yaml`

The manifest lives at the top of your repository and says **what** to run: jobs, their commands, where they may run and
how they depend on each other. It never says **where** a job runs. Provider names, runner labels, workflow IDs and
remote URLs are account facts and live in the hub's [`config.yaml`](config.md).

`ciproxy init` writes a starting point. Everything below is checked against `internal/manifest`.

## Rules of the file

- One YAML document. An empty file, or a file with a second document, is an error.
- **Unknown keys are errors at any depth.** A typo is reported, never ignored.
- Every violation is reported at once, each with its field path (`jobs.fast.run[0]: empty script`).
- `ciproxy run` reads the manifest **from the commit it submits**, not from the working tree, and validates it before
  anything leaves the machine (a bad manifest exits `64`). The hub reads it again from the pinned commit; the client
  sends neither the manifest nor any hash, so a stale or wrong client cannot certify a result.

## A complete example

```yaml
version: 1
project: example-app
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

## Top-level keys

| Key | Type | Default | Rule |
|---|---|---|---|
| `version` | integer | none, required | Must be `1`. |
| `project` | string | none, required | `[a-z0-9-]+`. The identity of the project across clones and worktrees; it names the hub's bare repository, the worker's mirror and the result cache. `ciproxy init` derives it from the repository's directory name, lowercased, with runs of other characters turned into `-` (`example-app` when nothing is left). |
| `defaults` | map | empty | Values merged into every job that leaves the field unset: `timeout`, `workspace`, `retry` only. |
| `supersede` | map | empty | `branches_ignore`: a list of doublestar globs (see below). |
| `jobs` | map | none, required | At least one job. Job names match `[A-Za-z0-9][A-Za-z0-9_-]*` (they become path segments of a worker workspace). |
| `groups` | map of lists | none | A group is a named list of jobs. The name matches the same pattern, must not also be a job name, needs at least one member, and every member must be an existing job listed once. |

### `defaults`

| Key | Type | Built-in | Rule |
|---|---|---|---|
| `timeout` | duration | `30m` | A Go duration (`90s`, `30m`, `1h30m`). Must be positive. **The `d` day suffix of `config.yaml` is not accepted here.** |
| `workspace` | `clean` \| `reuse` | `clean` | See [`workspace`](#workspace). |
| `retry` | `infra` \| `never` | `infra` | See [`retry`](#retry-and-dedupe). |

### `supersede`

`branches_ignore` lists doublestar globs matched against the branch name (`main`, `release/*`, `feature/**`). A new run
of the same `(project, branch, target)` cancels the older active one (reason `superseded`, exit `79` for its client)
unless the branch is detached, matches one of these globs, or the run was submitted with `--no-supersede`. An invalid glob
is a validation error.

## Job keys

| Key | Type | Default | Rule |
|---|---|---|---|
| `run` | list of strings | none, required | At least one entry, none blank. Each entry is **one script**, run in order by the job's shell; the first non-zero exit stops the job. A multi-line entry is one script. |
| `requires` | map | any platform | Where the job may run. See below. |
| `shards` | integer | 1 | Split one job into 1–32 parts. See [Distributed tests](#distributed-tests). |
| `after` | list of job names | none | Ordering and gating inside one run. Names must be existing jobs, listed once; a cycle is a validation error. **No workspace or file is shared between jobs.** |
| `paths` | list of globs | whole tree | The job's complete inputs. They scope the result-cache key only. |
| `paths_ignore` | list of globs | none | Files excluded from `paths` for the cache key. |
| `env` | map of strings | none | Extra environment variables. Names match `[A-Za-z_][A-Za-z0-9_]*`. |
| `secrets` | list of names | none | Names of secrets defined in the hub's `config.yaml` `secrets:` block. Only these are injected; each name is a valid environment variable name. A name the hub config does not define makes the run fail with a `manifest` error (exit `64`). |
| `cache` | list | none | Directories kept warm between runs. Each entry: `key` (required, non-empty) and `paths` (required, at least one, none blank). See [Caches](#cache). |
| `container` | map | none | `image` (required): run the steps inside `docker run` with the workspace at `/work`. Implies `requires.docker: true`. |
| `artifacts` | list of globs | none | Files to collect after the job, relative to the checkout. Regular files only; symlinks are not collected. |
| `timeout` | duration | `defaults.timeout`, else `30m` | Positive Go duration. One budget from the first process start; on expiry the job's exit code is `124`. |
| `workspace` | `clean` \| `reuse` | `defaults.workspace`, else `clean` | See [`workspace`](#workspace). |
| `retry` | `infra` \| `never` | `defaults.retry`, else `infra` | See [`retry` and `dedupe`](#retry-and-dedupe). |
| `dedupe` | boolean | `true` | Whether a green result is cached. Forced to `false` by `retry: never`, even if you write `true`. |
| `shell` | `bash` \| `sh` \| `pwsh` \| `cmd` | `bash` on Unix, `pwsh` on Windows | How each `run` entry is executed. Chosen at execution time, so it is not part of the default merge. |

### Distributed tests

Update the submitting CLI and hub before adding `shards`. Existing workers can run the parts.

```yaml
version: 1
project: example-app
jobs:
  test:
    shards: 3
    run: ['./test-part "$CIPROXY_SHARD_INDEX" "$CIPROXY_SHARD_COUNT"']
  package:
    after: [test]
    run: [./package]
```

`ciproxy run package` pins one revision and schedules three worker jobs. Each receives its
one-based index and the total count. Your script must select its share of the tests and check
coverage. Ignoring the variables repeats the whole suite. When the count exceeds one, the
variables are reserved in both `env` and `secrets`. Omitting the key or setting it to 1 preserves
ordinary job behavior.

Groups and `after` use the original job name. All three parts must pass before `package` runs.
The hub prefers distinct eligible workers, then spare slots on the same worker. It queues any
remaining parts. Provider pins still apply. Each part gets its own logs, result cache, workspace
and artifact folder. Container cache keys get a suffix such as `--test--2-of-3`.
Use `ciproxy exec test--2-of-3` to reproduce just that part locally. See [the contract](spread.md)
for restart, retry and cancellation behavior.

### `requires`

| Key | Type | Default | Rule |
|---|---|---|---|
| `os` | string or list | any | Entries must be non-empty. The vocabulary is the one providers report: `linux`, `macos`, `windows` (**`macos`, not `darwin`**). |
| `arch` | string or list | any | `amd64`, `arm64`. |
| `docker` | boolean | `false` | The provider must have Docker. Implied by `container`. |
| `tags` | list of strings | none | Must be a subset of the provider's tags (the worker's `tags`). Entries must be non-empty. |
| `min_trust` | `hosted-ci` \| `private-vm` \| `local` | `hosted-ci` | The lowest [trust zone](config.md#trust-and-priority) allowed to run the job. Order: `hosted-ci` < `private-vm` < `local`. It governs where source (with its whole reachable history) and secrets may go. |

`os` and `arch` accept a scalar or a list. **A list declares the platforms equivalent for this job**: a green on one is a
green for all, so a cached result on `linux/arm64` satisfies a request that could also run on `linux/amd64`. Among the
admitted platforms the cheapest quota weight wins, then list order. The platform actually chosen is not part of the cache
key; the `requires` list is.

### `workspace`

- `clean` (default): `git checkout -f`, then `git clean -ffdx`. Nothing a previous job left behind survives (ignored
  files and nested repositories included), except declared cache paths that lie inside the workspace.
- `reuse`: `git clean -ffd`. Ignored files survive, so build outputs stay warm; **you** own their staleness. Untracked files
  that are not ignored are still removed, and declared cache paths are spared as well.

This applies on workers. A hosted runner starts from a fresh checkout every time.

### `retry` and `dedupe`

- `retry: infra` (default): after a **proven infrastructure failure** (the worker was lost, the provider failed before
  the job ran), the leg is tried once more on another provider where there is one. By writing `infra` you declare the job
  safe to run twice. A job that *ran and failed* is a real result and is never retried.
- `retry: never`: for jobs with side effects (publishing, deploying). The job is never retried, **never cached**
  (`dedupe` is forced to `false`) and after an uncertain outcome the leg ends `errored` rather than running again.
- `dedupe: false` with `retry: infra`: the job may be retried but its green is not cached. Use it for jobs that read
  inputs the cache key cannot see (commit metadata, the clock, external state).

### `cache`

```yaml
cache:
  - key: cargo-{{os}}-{{arch}}-{{hash "Cargo.lock"}}
    paths: [target, ~/.cargo/registry]
```

Directories kept warm between runs, so a build starts from its previous output.

- `key` is a template with three forms: `{{os}}`, `{{arch}}` and `{{hash "path/to/file"}}` (the sha256 of one file of the
  repository; the path is slash-separated, relative, and may not leave the repository). Any other `{{…}}` is an error.
- `paths` are relative to the checkout, absolute, or start with `~` (host-native, resolved by the job's shell against the
  worker user's home).
- **On a worker (native):** the listed paths stay in place across `clean`; the key is not used.
- **On a worker (container):** each path is a bind mount from `work/cache/<project>/<key>/…` under the worker's work
  directory, so a changed key (a lockfile bump) starts cold. A `~` path has no home inside an image and is skipped: that
  cache stays cold. A key is one job's at a time: a second job on the same worker that needs it waits (its log says so)
  until the first ends, so two jobs never write one cache directory together. On a Windows worker (Docker Desktop's
  Linux VM) each path is a Docker named volume of the same key instead, because bind mounts of NTFS folders are far
  slower there; the worker's `max_work_gb` bounds those volumes (see [worker caches](providers/worker.md#caches)).
- **On a hosted provider:** one provider cache step built from `ciproxy exec <job> --plan`:
  `key = ciproxy-<job>-<os>-<arch>-<hash of all entry keys>`, `restore-keys = ciproxy-<job>-<os>-<arch>-`, `paths` = the
  union of every entry's paths. A lockfile bump restores the previous cache instead of starting empty.
- A cache path that is `.` or escapes the workspace with `..` fails the checkout.

### Globs

`paths`, `paths_ignore`, `artifacts` and `supersede.branches_ignore` use [doublestar](https://github.com/bmatcuk/doublestar)
syntax: `*` stays within a path segment, `**` crosses segments, `{a,b}` alternates. An empty or malformed pattern is a
validation error.

## Effective job

The manifest you write is not what runs. Each job is first resolved into its **effective job**, field by field:

| Field | Resolution |
|---|---|
| `timeout` | job, else `defaults.timeout`, else `30m` |
| `workspace` | job, else `defaults.workspace`, else `clean` |
| `retry` | job, else `defaults.retry`, else `infra` |
| `requires.min_trust` | job, else `hosted-ci` |
| `dedupe` | `false` under `retry: never` (forced); else the job's value; else `true` |
| `requires.docker` | `true` when the job has a `container` |
| `shell` | left unset: the platform default is chosen where the job runs |

A target (`ciproxy run <target>`) names a job or a group. The run's legs are the named jobs plus every job they reach
through `after`, each as its effective job, in dependency order (ties broken by name). A job that follows a failed,
errored or canceled job is `skipped (dep_failed)`.

## What a cached green certifies

When a leg becomes runnable, the hub looks for a previous green with the same **input hash**:

```
input_hash = sha256( "v2" NUL project NUL job NUL sha256(canonical effective job JSON) NUL scoped_tree )
```

- The **effective job** is the whole job object after defaults are merged: its commands, env, `requires`, `cache`,
  `container`, timeout and every other field. Change any of them and the key changes. Editing a *different* job does not.
- `scoped_tree` is the root tree SHA of the commit when the job has no `paths` or `paths_ignore`. Otherwise it is the
  sha256 of the `git ls-tree -r -z` records of the files that match `paths` and miss `paths_ignore`. So a docs-only commit
  hits the previous green for a job whose `paths` exclude docs, and a commit that changes only a commit message hits
  too: **the key is the content, not the commit**.
- Because `paths` are the job's declared *complete inputs*, a file outside them can change without invalidating the cache.
  If a job reads something its `paths` do not cover, widen `paths` or set `dedupe: false`.
- The key is computed by the hub from the pinned commit. `--no-cache` skips the lookup (the result is still stored).

A green is stored only when the attempt passed, the job is cacheable (`dedupe` true, not `retry: never`), the run was not
canceled, its artifacts arrived complete, and, for a hosted provider mapped by workflow (Xcode Cloud), the mapping says
`equivalent: true`. An entry lives for the shortest of `retention.cache`, `retention.logs` and (when the job declares
`artifacts`) `retention.artifacts`, so a hit always has its log and artifacts.

## Environment of a job

A job does not inherit the runner's environment. It gets a fixed base list (on Unix `PATH HOME USER LOGNAME LANG LC_ALL
LC_CTYPE TZ TERM TMPDIR`; Windows has its own set), then `CI=true`, then the job's `env`, then its declared `secrets`;
a later source replaces an earlier one. A secret present on the worker or in a shared hosted stub never reaches a job that
did not declare it. In container mode a job may not set `PATH`, `HOME`, `USERPROFILE` or `DOCKER_*`.

A secret's value is replaced by `***` in logs; see [Security](security.md) for what that does and does not cover.

## Running a job without a hub

`ciproxy exec <job>` runs one job of the manifest in the current checkout with the same executor a worker uses. It needs
no hub and is the way to debug a job locally:

```sh
ciproxy exec fast                  # run it here; the job's output goes to stdout
ciproxy exec fast --plan           # print {"key":…,"restore_key":…,"paths":[…]} for the cache step, run nothing
```

A secret the job declares must be set in the process environment (a missing one exits `64`). The result file and collected
artifacts go to `ciproxy-out/` unless `--out DIR` says otherwise (a relative path is resolved against the checkout).
