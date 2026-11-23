# Vendor fixtures

JSON the adapters' `httptest` fakes serve (DESIGN §7.2–7.4, IMPLEMENTATION_PLAN M3). One folder per vendor.
`TestVendorFixtures_ParseAreListedAndMatchTheContract` (`internal/stubs`) checks that every file parses and is
listed below, and that the fixtures which carry contract names use the frozen ones of `internal/stubs/contract.go`.

**Honest status.** No fixture here was captured from a live vendor: they were written in U3.0 from the facts adopted
in `reconciliation.md` D3 and from the vendors' public API references. Status column:

- **verified (D3)**: the fact is one of those D3 adopted into the design.
- **design**: stated by DESIGN §7 without a `⚠ verify`, with the object shape taken from the vendor's public API
  reference. Fields beyond those the design uses are a plausible subset, not a recording. The unit that consumes it
  confirms it against the vendor's documentation (`docs/providers/<name>.md`).
- **⚠ verify**: DESIGN marks it open (or this unit could not confirm it). The adapter must check it and keep its
  designed fallback (`ErrUnsupported`) either way. A fixture of this kind is a placeholder shape, not evidence.

Files holding `status`, `headers` and `body` describe a whole HTTP response (the fake serves exactly that); the other
files are a response body or a request body. `*_mapping.json` files are tables for table-driven tests: `expect` is the
`provider.Phase` the adapter must report (`error:invalid` means a `provider.Error` of class `invalid`).
Hosts under `ci.example.com` stand for a vendor's signed blob store, never for its API; the tests point the vendor's
API base URL at an `httptest` server instead of the real host. All names, IDs and URLs are placeholders.

| File | Encodes | Status |
|---|---|---|
| `github/dispatch_request.json` | §7.2 dispatch body: `ref`, inputs `{attempt, job, sha, runs_on, timeout_min}` (all strings), `"return_run_details": true` | verified (D3) |
| `github/dispatch_response_200.json` | §7.2 `200` reply `{workflow_run_id, run_url, html_url}` that becomes the handle. The `204` reply has no body and needs no file | verified (D3) |
| `github/runs_list.json` | §7.2 Reconcile: `…/runs?event=workflow_dispatch&created=>=…` with one run titled `ciproxy <attempt>` and one foreign run | verified (D3: run-name fallback) |
| `github/run.json` | §7.2 Poll: `GET /actions/runs/{id}` (the fake adds `ETag` and answers `304` to `If-None-Match`) | design |
| `github/run_status_mapping.json` | §7.2 Poll mapping: `success` passed, `failure` and `timed_out` failed, `cancelled` canceled, `startup_failure` invalid. Other conclusions (`skipped`, `neutral`, `action_required`, `stale`) are not specified by the design | design |
| `github/jobs.json` | §7.2 logs and billing: `GET /actions/runs/{id}/jobs` gives the job ID for the log route, and start and end times for the per-job minute | design |
| `github/job_logs_redirect.json` | §7.2 logs: the `302` to a signed blob on another origin, fetched with no credential (I8) | design |
| `github/artifacts_list.json` | §7.2 artifacts: `GET /runs/{id}/artifacts`, `archive_download_url` on the API origin, name `ciproxy-<attempt>` | design |
| `github/artifact_zip_redirect.json` | §7.2 artifacts: the `302` from `archive_download_url` to a signed blob (I8) | design |
| `github/rate_limit_primary_403.json` | §4.4, §7.2: `403` with `x-ratelimit-remaining: 0` and `x-ratelimit-reset` (unix seconds) is `rate_limit` | design |
| `github/rate_limit_secondary_403.json` | §7.2 gotchas: a secondary limit is a `403` with `retry-after` | design |
| `github/status_request.json` | §7.2 commit status: body of `POST /repos/{o}/{r}/statuses/{sha}`, `context: ciproxy/<job>` | design |
| `github/status_201.json` | §7.2 commit status: the created status | design |
| `github/status_422.json` | §7.2 commit status: `422`, the commit is not on GitHub, skipped | design |
| `github/billing_multipliers.json` | §7.2 billing weights per runner OS, as commonly published for GitHub-hosted runners. Illustration only: the operator's `quota.weights` is what an adapter uses | ⚠ verify |
| `appstoreconnect/ci_build_runs_create_request.json` | §7.3 dispatch: `POST /v1/ciBuildRuns` with relationships `workflow` and `sourceBranchOrTag` | verified (D3) |
| `appstoreconnect/ci_build_runs_create_response.json` | §7.3 dispatch: `data.id` is the handle; `sourceCommit` is `null` while pending | verified (D3) |
| `appstoreconnect/ci_build_run_running_no_commit.json` | §7.3, §3.1: a running build whose `sourceCommit` is still empty; `ObservedCommit` stays empty | verified (D3: commit checked in Poll once populated) |
| `appstoreconnect/ci_build_run_complete.json` | §7.3 Poll: a completed build with `sourceCommit.commitSha` | verified (D3) |
| `appstoreconnect/ci_build_run_status_mapping.json` | §7.3 Poll mapping of `executionProgress` and `completionStatus`; `FAILED` reports exit `1` | design |
| `appstoreconnect/scm_git_references.json` | §7.3 ref indexing: `GET /v1/scmRepositories/{id}/gitReferences` once the owned branch is indexed. How long indexing takes is assumption A3, provable only by the live smoke | design |
| `appstoreconnect/scm_git_references_not_indexed.json` | §7.3 ref indexing: the owned branch is not listed yet, a `Definite` dispatch failure after `ref_sync_timeout` | design |
| `appstoreconnect/ci_products.json` | §7.3 `Probe`: products into `Status.Detail` | design |
| `appstoreconnect/ci_workflows.json` | §7.3 `Probe`: workflows of a product into `Status.Detail` | design |
| `appstoreconnect/ci_build_runs_for_workflow.json` | §7.3 Reconcile: builds of a workflow whose source reference is the owned ref. The list endpoint, its filters and whether `include` exposes the reference are unconfirmed; fallback `ErrUnsupported` ⇒ `unknown` | ⚠ verify |
| `appstoreconnect/ci_build_actions.json` | §7.3 logs and billing: build actions, whose durations sum to `BilledMinutes` | design |
| `appstoreconnect/ci_issues.json` | §7.3 logs: issues written as log text | design |
| `appstoreconnect/ci_artifacts.json` | §7.3 artifacts: `downloadUrl` is signed and fetched credential-free (I8) | design |
| `appstoreconnect/error_401.json` | §6.2, §4.4: a `401` JSON:API error body is `auth` | design |
| `codemagic/builds_create_request.json` | §7.4 dispatch: `{appId, workflowId, branch, environment.variables}` with the three `CIPROXY_*` variables | verified (D3) |
| `codemagic/builds_create_response.json` | §7.4 dispatch: `{buildId}` | verified (D3) |
| `codemagic/build_status_mapping.json` | §7.4 Poll: `finished` passed, `failed` and `timeout` failed, `canceled` canceled, `skipped` infra_error, the rest queued or running. The intermediate status names are not listed by the design | design |
| `codemagic/build_get_finished.json` | §7.4 Poll, logs, artifacts: `GET /builds/{id}`. The field names of the step log URLs (`buildActions[].logUrl`) and artifacts (`artefacts[].url`) are unconfirmed, and so is whether an artifact URL is signed or needs the `x-auth-token` (on the API origin the client attaches it by the origin rule, elsewhere never) | ⚠ verify |
| `codemagic/builds_list.json` | §7.4 Reconcile: builds for `(appId, workflowId, branch)` since `CreatedAt`. The list endpoint and its filters are unconfirmed; fallback `ErrUnsupported` ⇒ `unknown` | ⚠ verify |

Not fixtures, by design: the Codemagic cancel reply (`200` and `208` are both accepted and the body is never read),
the Codemagic error bodies (unconfirmed, so adapters must not parse them) and the GitHub `204` dispatch reply (empty).
