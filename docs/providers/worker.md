# worker provider (`type: worker`)

A worker is a machine **you** own that runs jobs for the hub. One `providers` entry is one provider is one machine, and one
`ciproxy worker` process serves it. The worker **dials the hub** and long-polls for assignments, so it needs no inbound port
and can sit behind NAT. Trust zone `local` or `private-vm`, as you configure it; source arrives as a git bundle, logs are
pushed by the worker as the job runs.

## Requirements on the worker machine

| Need | For |
|---|---|
| `git` 2.30 or newer on `PATH` | Fetching bundles, checking out workspaces. |
| `bash` on `PATH` (Unix) | The default job shell: each `run` entry is a script run with `bash -euo pipefail`. A manifest can pick `shell: sh` instead. |
| `pwsh` (PowerShell 7) on `PATH` (Windows) | The default job shell on Windows (`pwsh -NoProfile -File`). `shell: cmd` and `shell: bash` (Git Bash) are alternatives. |
| `docker` CLI and a running daemon | Only for jobs with `container:` or `requires.docker`. The worker probes about once a minute and advertises Docker only while the daemon answers. |
| Your own toolchains | ciproxy installs nothing: the job runs with the worker user's tools. |

## Setup

1. **Create a dedicated OS account** for the worker (`ciproxy` on Linux, a service account on macOS or Windows). A worker
   runs your repository's code with the account's privileges and the hub-held secrets you allow it, so anyone with a shell
   or Docker access to the machine is inside the trust boundary. Do not run it as an administrator or as your own login.
2. **Add the provider on the hub.** The `trust` is yours to state: a worker never reports its own.

   ```yaml
   providers:
     - {id: mac-1, type: worker, trust: local, priority: 100, token: file:secrets/mac-1.token}
   ```

   Create a long random token (at least 6 bytes; use 32 or more characters), keep it in a `0600` file or a secret store, and
   give **each worker its own value**:

   ```sh
   mkdir -p -m 700 ~/.ciproxy/secrets
   (umask 077; head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \n' > ~/.ciproxy/secrets/mac-1.token)
   ```

3. **Write the worker's `config.yaml`** on that machine, with only the `worker:` block (and, if you like, a `client:` block):

   ```yaml
   worker:
     id: mac-1                          # the provider id above
     hub: https://hub.example.internal:7878
     token: file:secrets/mac-1.token    # the same value
     slots: 2
     tags: [xcode, docker]
   ```

   For an `https://` hub with a private certificate authority add `ca: certs/hub-ca.pem` (relative to the config home). For a
   plain `http://` hub across a network, see [`insecure_listen`](../config.md#hub). Every key is described in
   [`docs/config.md`](../config.md#worker).
4. **Start it**: `ciproxy worker` (or `ciproxy worker --config PATH`). It prints `ciproxy worker mac-1: syncing with <hub>`.
   For a long-running install use the unit files in [`docs/service/`](../service/README.md).
5. **Check it from any client**: `ciproxy providers` lists it with its platform and when the hub last heard from it;
   `ciproxy providers --probe mac-1` adds `accepting true|false`.

Only one `ciproxy worker` process may serve a worker ID. A second process with the same ID takes over the session and the
first one's jobs are killed and retried.

Exit codes: `0` after a graceful stop (SIGINT or SIGTERM: it cancels its jobs and posts what can be posted), `64` for a
usage or configuration error (no `worker:` block, unusable token), `1` when it stops on an error.

## Platforms and tags

The worker reports its OS and architecture itself, in the manifest's vocabulary (`macos`, `linux`, `windows`; `amd64`,
`arm64`), plus whether Docker answers and the `tags` you configured. A job runs here only when its `requires` match:
`os` and `arch` among them, `docker` available, and every `requires.tags` entry among the worker's `tags`.

## Workspace rules

Everything lives under the worker's `work_dir` (default `<config home>/work`):

```
work/
  repos/<project>.git        a mirror, fed by incremental bundles from the hub
  ws/<project>/<job>/<n>     one git worktree per running slot of a job; n is the lowest free index
  cache/<project>/<key>/…    container-mode cache directories
  logs/<lease>.log           the log spool, until the hub acknowledges it
  out/<lease>/               result file and collected artifacts, per lease
  tmp/                       bundles in transit
  leases.json                the journal of running process groups and containers
```

On every job the worktree is checked out at the leased commit (`checkout -f`) and then cleaned according to the job's
[`workspace`](../manifest.md#workspace): `clean` (default) removes everything not tracked, ignored files included, except
declared cache paths inside the workspace; `reuse` keeps ignored files and the author owns their staleness. The worktree
directory itself is kept between jobs, which is what keeps `reuse` and the caches warm; a broken worktree is rebuilt.
Two slots running the same job use different indices, so they never share a checkout.

## Caches

A job's [`cache`](../manifest.md#cache) paths are kept warm in two different ways:

- **Native job:** the listed paths stay where they are across `clean` (relative paths inside the worktree are spared by the
  clean; absolute and `~` paths are on the host and are never touched). The key is not used. A cache that must not
  outlive a changed lockfile needs the job to clear it itself.
- **Container job:** each relative or absolute path is a bind mount from `work/cache/<project>/<key>/…`, where `<key>` is the
  rendered key template. A changed key starts that cache cold. A `~` path is skipped (there is no home inside an image).
  A key is held by one job at a time: on a worker with `slots` above 1, a second job that needs a key in use waits for
  it (`waiting for cache … in use by another job on this worker` in its log), taking all its keys at once, and its
  timeout starts only when it runs.

  On a **Windows** worker each such path is a Docker named volume instead (`ciproxy-cache-<key hash>-<path hash>`):
  Docker Desktop's engine is a Linux VM, and a bind-mounted NTFS folder is about 180× slower than a volume for
  small-file work. `work/cache/<project>/<key>` keeps only the key's stamp for the janitor, which sizes the volumes,
  counts them against `max_work_gb`, removes them with their key, and removes volumes whose key is gone. Set
  `max_work_gb` on a Windows worker: Docker Desktop's virtual disk may not shrink when files are deleted, so the
  free-disk floor alone is a poor guard there.

Caches are local to the machine; there is no cache sync between workers.

## Docker mode

A job with `container: {image: …}` runs each `run` entry as

```
docker run --rm --label ciproxy.worker=<id> --label ciproxy.attempt=<lease> \
  -v <workspace>:/work -w /work [-v <cache mounts>] -e NAME … <image> sh -ec <script>
```

- The image needs `sh`. The workspace is `/work`.
- The container sees only the job's own variables: `CI=true`, the job's `env` and its declared secrets. `-e NAME` passes the
  value through the docker client's environment, **never on the command line**. The value is nevertheless visible in
  `docker inspect` until `--rm` removes the container: that is inside the declared trust boundary.
- A container job may not set `PATH`, `HOME`, `USERPROFILE` or `DOCKER_*` (the docker client needs them).
- Containers are labeled so that cancel, a lease fence and the start-up sweep can remove them by label.

## Timeouts, cancel and the lease fence

- The worker enforces the job's `timeout` on its own monotonic clock from the first process start and reports `timeout`
  (exit `124`). The hub requests a cancel at the start time plus the timeout plus 60 s as a backstop.
- A cancel stops the job's process group with `SIGTERM`, waits 10 seconds, then `SIGKILL` (Windows: the Job Object is
  terminated, Docker: the container is removed). A cancel the hub asked for is posted as a failed result with exit `143`,
  which the hub records as canceled; a worker shutdown posts no result.
- **The self-fence.** If the worker cannot complete a sync with the hub within 45 seconds, it kills the job tree
  **immediately** and discards the result, because after 60 seconds the hub may give that leg to another provider. It fences
  on whichever of the monotonic and the wall clock reaches 45 seconds first, so a laptop that slept does not run on.
  A hub restart longer than 45 seconds therefore kills running jobs.

## Load: a worker that stops accepting

The worker computes `accepting` from its own load: at or above `max_cpu` (default `0.85` of the CPUs, by the 1-minute load
average) or below `min_free_mem_mb` (default 2048), it takes no new job until the load drops to 90% of `max_cpu` and the
free memory is a quarter above its floor. **Queued runs wait silently meanwhile.** See
[the worker block](../config.md#load-thresholds-a-worker-that-has-stopped-accepting) for how to see it
(`ciproxy providers --probe ID`, `ciproxy providers --json`).

## Containment limits

Process containment starts before the job's own code runs, and it fails closed, but it is **not a sandbox**:

| Platform | What it guarantees | What it does not |
|---|---|---|
| Linux, macOS | The job gets its own process group; cancel and fence kill the whole group. Linux also asks the kernel to kill the job if the worker dies. | A process that calls `setsid` leaves the group and escapes. Use a container for strict isolation. |
| Windows | The process is created suspended, assigned to a Job Object that kills the tree when closed, then resumed. If the assignment fails, the process is terminated unresumed. | |
| Docker | `--rm`, labels, removal by label until no container is left. | The host's Docker daemon is shared with the account; environment values are visible in container metadata. |

After a crash the worker sweeps at its next start: it removes every container carrying its label and kills a journaled
process group only if the group's leader still has the recorded start time (a reused process ID that belongs to something
else is left alone). Jobs are never resumed.

**Untrusted code is not supported**: no forks or external pull requests. A worker executes your code with your secrets as
its account. See [Security](../security.md).
