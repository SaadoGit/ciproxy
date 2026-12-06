# github-actions provider

Spills a job to GitHub Actions by dispatching a generated `workflow_dispatch` stub (DESIGN §7.2). Package
`internal/provider/githubactions`; commit statuses are `internal/ghstatus`. The adapter is `RefReachable`,
`LogAfter`, `ResultFile`, trust `hosted-ci`.

## Setup

1. Generate the stub on the repository's **default branch** (`ciproxy init --stub github-actions --install …`, run at the
   top of the repository after `ciproxy init`). It writes `.github/workflows/ciproxy.yml` and refuses to overwrite one
   that exists unless you pass `--force` (the stub is generated whole: merge your changes by hand). GitHub runs a
   dispatched workflow's definition from the `ref` it is dispatched on, which the adapter sets to `default_branch`; the
   code under test is checked out by the stub at `inputs.sha`, so the commit only has to be reachable on GitHub (§5.4).
   Commit the stub to the default branch **before** the first dispatch.

   `--install` says how the runner gets ciproxy:

   | Mode | Meaning |
   |---|---|
   | `source@REV` | The stub builds `github.com/SaadoGit/ciproxy/cmd/ciproxy` at `REV` (a full 40-hex commit or a tag name) with `go install`. Needs Go on the runner (GitHub's hosted images have it) and a published module at that path. |
   | `release` | The stub downloads a release archive and verifies its SHA-256. **Until a release is published its checksums are placeholders**, so such a stub fails at verification (and `init` warns you). Use `source@REV` until then. |
2. Create a token (below) and expose it to the hub, for example `GITHUB_DISPATCH_TOKEN`.
3. If a job declares `secrets`, add each as a **repository secret** with the same name. The stub binds a secret only to
   the step that runs the job, and only when `inputs.job` is a job that declares it; the checkout uses
   `persist-credentials: false`. Hub-held `secrets:` values are never sent to a hosted provider.
4. Add the provider to the hub config:

```yaml
providers:
  - id: gha
    type: github-actions
    priority: 50
    token: env:GITHUB_DISPATCH_TOKEN
    max_concurrent: 4
    projects: {example-app: {repo: example-org/example-app, workflow: ciproxy.yml, default_branch: main}}
    runners: {linux/amd64: ubuntu-24.04, macos/arm64: macos-15}      # "os/arch": runner label
    quota: {monthly_minutes: 2000, reset_day: 1, weights: {linux: 1, windows: 2, macos: 10}}
```

The key under `projects` is the manifest's `project` name (not `owner/name`; that goes in `repo`). `runners` keys are
`os/arch` in the manifest vocabulary (`macos`, not `darwin`); a platform with no entry cannot be dispatched.

`runners` serves two purposes: the label sent as `runs_on` for a platform, and (read backwards) the platform of a
finished job, so its minutes get that platform's weight. `ciproxy providers --probe gha` checks that each workflow exists
and prints the rate-limit headers of the answer.

## Operator duties

GitHub Actions needs only that the commit is **reachable** from a branch on GitHub. When it is not (an unpushed commit),
ciproxy can publish it to `_ciproxy/<run-id>` **only if you set `ephemeral_refs: true`** for the project. If you do:

- **Exclude `_ciproxy/**` from every push-triggered workflow** of the repository, other than the generated stub, which
  has no push trigger:

  ```yaml
  on:
    push:
      branches-ignore: ['_ciproxy/**']
  ```

  Otherwise every ciproxy run also starts your push workflows on the ephemeral branch, which costs minutes and can run
  deploy steps.
- Or point the project's `remote.url` and this provider's `repo` at a **dedicated CI mirror** with no other triggers.
- Or leave `ephemeral_refs` off: a commit that is not already on GitHub then runs on your workers only.

A wildcard branch ruleset or a rule against workflow-file changes can reject the push; the run then stays on workers
(see Gotchas). Publication and dispatch use **separate credentials** (`projects.<name>.remote.token` and this provider's
`token`); the dispatch token is never widened to make a push pass. See
[`docs/config.md`](../config.md#operator-duties-for-ephemeral-refs).

## Limits worth knowing

On the runner, `ciproxy exec` replaces the job's declared secret values, and their base64 and URL-encoded forms, with
`***` in the job's output, and the hub scrubs its own credentials (client, provider, worker and remote tokens) from every
log it stores, hosted output included. **Other encodings or transformed values are not caught**, and a secret shorter than
6 bytes is refused. The pre-publication scan is a high-signal filter, not a secret scanner. A job that prints a secret in
another form leaks it into the hosted log. See [Security](../security.md).

## What the stub must contain

The names are frozen in `internal/stubs/contract.go`; the generator and the adapter both use them.

```yaml
run-name: ciproxy ${{ inputs.attempt }}      # how Reconcile recognises its run
on:
  workflow_dispatch:
    inputs: {attempt: …, job: …, sha: …, runs_on: …, timeout_min: …}   # five inputs, all strings
permissions: {contents: read}
# runs-on: ${{ inputs.runs_on }}, timeout-minutes from inputs.timeout_min, inputs reach scripts only through env:,
# actions/upload-artifact (if: always()) uploads ciproxy-out/ as ciproxy-<attempt>
```

## Token

| Use | Fine-grained token permission | Classic token |
|---|---|---|
| Dispatch, cancel | Actions: **write** | `repo` |
| Probe, list runs and jobs, logs, artifacts | Actions: read (grant "Read and write") | `repo` (private repositories) |
| Commit statuses (`ghstatus`) | Commit statuses: **write** | `repo:status` (statuses only) or `repo` |

The token is sent only to the API origin (I8): `provider.HTTPClient` drops it on any redirect that leaves the origin,
so the log and artifact blob stores never see it. It is never in `Handle.Data`, an error or a log.

## Behaviour

- **Dispatch** sends `ref`, the five inputs and `"return_run_details": true`. `200` returns the run ID: that is the
  handle. `204`, or any success without a run ID, is an *ambiguous* error (`Definite: false`) and the hub reconciles.
  A 4xx is `Definite`.
- **Reconcile** lists `…/workflows/{file}/runs?event=workflow_dispatch&created=>=<CreatedAt − 2m>` (100 per page, at most
  10 pages) and returns the runs whose `display_title` is `ciproxy <attempt>`. It never creates a run. A truncated list
  with no match is a transient error, never "not created".
- **Poll** is `GET /actions/runs/{id}` with `If-None-Match`; a `304` reuses the last answer. `success` → `passed`;
  `failure`, `timed_out` (Detail `timeout`) → `failed`; `cancelled` → `canceled`; `startup_failure` → an `invalid`
  error; any other conclusion (`skipped`, `neutral`, `stale`, `action_required`) → `infra_error`, since it says nothing
  about the job. `queued`/`waiting`/`requested`/`pending` → `queued`; `in_progress` → `running`. `ObservedCommit` stays
  empty: the run's `head_sha` is the stub's commit on the default branch, not the one under test. The result file
  (§3.2) proves what was built.
- **ETag cache.** The adapter keeps the last ETag and Progress per run ID in memory (at most 256 entries, then it is
  cleared). It is a cache, not job state (W5): losing it, as a restart does, only means the next Poll sends no ETag.
- **BilledMinutes** (terminal runs only) is Σ over the run's jobs of ceil(job minutes) × weight, where the weight is
  `quota.weights` for the platform whose runner label the job ran on. A job on a label that no `runners` entry names
  weighs 1; a job that never started bills nothing.
- **StreamLogs** (after the run is terminal) writes each job's log under a `=== job <name> ===` line. The job log
  route answers `302` to a blob store; the client follows it without the credential.
- **FetchArtifacts** finds the artifact `ciproxy-<attempt>`, downloads its zip and extracts it with
  `fsstore.ExtractZipDir` (caps: 2000 files, 500 MiB; zip slip, absolute paths and links are refused and nothing
  is left behind). `ciproxy-result.json` arrives with the rest.
- **Cancel** is `POST …/cancel`; a `409` (the run already finished) is not an error.
- **Handle.Data** is `{repo, workflow, run_id, attempt}`. `attempt` is there because `FetchArtifacts` receives only the
  handle and must name the artifact; it is an ID, not a secret.

## Commit statuses (`internal/ghstatus`)

Statuses are reported for legs run by **any** provider when the run is submitted with `ciproxy run --report`, or always
for a project whose `commit_status.provider` names a `github-actions` provider (its token is the one that posts; it needs
the Commit statuses permission above). They are posted from an outbox after the database transaction, so a restart loses
none.

`Post(ctx, repo, sha, context, state, targetURL, description)` sends `POST /repos/{o}/{r}/statuses/{sha}`.
`ForLeg(job, legState)` gives context `ciproxy/<job>`; `ForGroup(target, legStates)` gives `ciproxy/<target>`.

| Leg state | Status |
|---|---|
| `passed` | `success` |
| `failed` | `failure` |
| `errored`, `canceled`, `skipped`, anything unknown | `error` (never success) |
| `created`, `blocked`, `queued`, `assigned`, `running` | `pending` |

A group is `pending` while any leg is, else `failure` if any leg failed, else `error` unless every leg passed. A `422`
(GitHub does not have the commit) is skipped: `Post` returns nil. Descriptions are cut to 140 characters. The outbox
that calls this is the hub's.

## Gotchas

- Secondary rate limits arrive as `403` with `Retry-After`; primary ones as `403` or `429` with
  `x-ratelimit-remaining: 0` and `x-ratelimit-reset`. Both are class `rate_limit` with `RetryAfter` set from the headers.
- A wildcard branch ruleset can reject the ephemeral ref the hub pushes (§5.4 "Blocked").
- The log and artifact links GitHub redirects to expire after one minute: they are fetched at once and never stored.
- An artifact is deleted after the repository's retention period (a `410` on download, or `expired` in the list). The
  adapter then fails the fetch; the job is never re-run to recover output (I5).
- `workflow_dispatch` accepts at most 25 inputs; the adapter sends five.
- Workflow-level problems (a missing `workflow_dispatch` trigger, an unknown input) are `422`/`404` on dispatch: class
  `invalid`, `Definite`, surfaced to the operator.

## `⚠ verify` results

Checked on **2026-11-23** against docs.github.com (REST reference, billing and search-syntax pages, the GitHub
changelog), read through a web-fetch tool that summarises the page, not from a live account. Nothing below contradicts
DESIGN, so there is no R6 note.

| Item | Result |
|---|---|
| `return_run_details` returns `200` with the run | **Confirmed.** Changelog "Workflow dispatch API now returns run IDs", 2026-02-19: a new optional boolean `return_run_details`; with it the endpoint returns `200` with the workflow run ID, API URL and workflow URL; without it the old `204`. The REST reference page, as fetched, documents the three `200` fields and lists no `204`. It showed only `ref` and `inputs` as parameters, so the parameter itself rests on the changelog. Whether GitHub Enterprise Server supports it is not documented there; the `204` → Reconcile fallback covers it. |
| Billing rounds each job up to a whole minute | **Confirmed.** Billing reference: "GitHub rounds the minutes and partial minutes each job uses up to the nearest whole minute." |
| Billing multipliers (Linux 1, Windows 2, macOS 10) | **Not confirmed, and no longer how GitHub states it.** The billing pages list only USD per minute: Linux 2-core x64 $0.006, Linux arm64 $0.005, Windows 2-core $0.010, macOS 3/4-core $0.062 (larger runners have their own rates), and use no "multiplier" wording. The ratios (about 1 : 1.7 : 10.3) are not 1 : 2 : 10. The fixture `billing_multipliers.json` stays an illustration. The adapter uses only the operator's `quota.weights` (the fallback DESIGN names), which stays the authority. |
| `created=>=<time>` on the runs list | **Partly confirmed.** The runs-list reference says `created` takes a date-time range and points to the search syntax, which accepts `>=` and ISO 8601 times such as `2026-01-01T10:00:00Z`. It shows no literal example of `>=` with a time. The adapter sends `>=<RFC3339 UTC>`, URL-encoded. Not proven live. |
| Cancel replies `202`, or `409` | **Confirmed** as status codes; the reference does not say when `409` occurs. The adapter treats it as "nothing to cancel". |
| Job logs and artifact download answer `302`, links expire after 1 minute | **Confirmed.** An expired artifact is `410 Gone`. |
| `per_page` maximum 100; `filter=latest` is the jobs default; `name` filters artifacts | **Confirmed.** A filtered runs search is capped at 1,000 results. |
| Run `conclusion` values | **Partly confirmed.** The reference lists `action_required`, `cancelled`, `failure`, `neutral`, `skipped`, `stale`, `success`, `timed_out` and the in-flight statuses `in_progress`, `queued`, `requested`, `waiting`, `pending`. It does **not** list `startup_failure`, which DESIGN maps to `invalid`. The adapter maps it as designed and sends every unlisted conclusion to `infra_error`; whether GitHub reports `startup_failure` as a run conclusion is unconfirmed. |
| Commit status states and `422` | **Partly confirmed.** The states `error`, `failure`, `pending`, `success` are confirmed, with a limit of 1,000 statuses per SHA and context. The reference lists only `201` and documents no `422` and no description limit, so "422 means the commit is not on GitHub" rests on DESIGN and the fixture. The adapter skips any `422`. |
| Token permissions | **Confirmed.** Fine-grained: Actions write for dispatch and cancel, Actions read for the rest, Commit statuses write for statuses. |
