# Codemagic provider

Type `codemagic` (DESIGN §7.4). Hosted CI, trust zone `hosted-ci`, `RefTip`, `LogAfter`, `ResultFile`. It builds a
**branch whose tip is the commit**; the generated `codemagic.yaml` stub guards the SHA with
`ciproxy exec --expect-sha`, so a branch that moved fails as `sha_mismatch`, never as a wrong result.

## Setup

1. In Codemagic, create or open the app for the repository and copy its **app ID** (the app's URL contains it).
2. Create an API token (Codemagic user settings, "API token"). It is personal to its user and has that user's role in
   the team: Codemagic has no narrower token. Keep it in a file of mode 0600 or an environment variable, never in
   `config.yaml` itself.
3. Add the provider to the hub's `config.yaml`:

```yaml
providers:
  - id: codemagic-1
    type: codemagic
    token: env:CODEMAGIC_TOKEN
    projects:
      example-org/example-app:
        app_id: "<app id>"
        workflows:
          "linux/amd64": ciproxy-linux     # key under `workflows:` in codemagic.yaml
          "darwin/arm64": ciproxy-mac
    quota: { monthly_minutes: 500, reset_day: 1 }   # optional
```

4. Put the stub in the repository (`ciproxy init --stub codemagic`, U3.6) and push it to **every branch ciproxy
   builds**. Codemagic reads `codemagic.yaml` from the built branch: a branch without the stub has no such
   workflow, and the attempt fails as `invalid` (or, if Codemagic starts the build and then cannot read the file,
   `failed` without a result file, which the hub reports as `infra_error`, `setup`).
5. `ciproxy providers --probe` calls `GET /apps/{id}` for each configured app.

The stub contract the adapter relies on: the build gets the variables `CIPROXY_ATTEMPT`, `CIPROXY_JOB` and
`CIPROXY_SHA` from the dispatch request and runs `ciproxy exec --expect-sha "$CIPROXY_SHA" --attempt
"$CIPROXY_ATTEMPT" "$CIPROXY_JOB"`. It publishes the output directory `ciproxy-out` as **either** one artifact named
`ciproxy-out.zip` (extracted into the attempt's directory, same rules as `fsstore.ExtractZip`: no `..`, no links, 2000
files, `artifact_max_mb`) **or** one artifact per file (saved by file name). `ciproxy-result.json` must end up at the top
of the attempt's directory either way. Publishing must run when the script fails.

## What each call does

| Call | Codemagic |
|---|---|
| Dispatch | `POST /builds` `{appId, workflowId, branch, environment: {variables}}` → `buildId` (the handle). A 4xx is definite; a 5xx, a lost reply or a reply without `buildId` is ambiguous and goes to Reconcile |
| Reconcile | `GET /builds?appId=…&branch=…`, then keeps the builds of the configured workflow created since `CreatedAt − 2m` (the hub's and Codemagic's clocks need not agree). All of them are returned; the hub applies exactly-one. A build in the window that names no workflow, or a list endpoint answering 404, 405 or 501, is `ErrUnsupported` ⇒ the attempt is `unknown`, never redispatched |
| Poll | `GET /builds/{id}`: `finished` passed; `failed`, `timeout` failed; `canceled` canceled; `skipped` infra_error; `queued`, `initializing`, `waiting` queued; every other status running. Times from `startedAt` and `finishedAt`. `ObservedCommit` is `commit.hash` when it is a full hash |
| Cancel | `POST /builds/{id}/cancel`; any 2xx is accepted (200 stopped, 208 already finished). The hub keeps polling |
| StreamLogs | each `buildActions[].logUrl`, under a `==> step name <==` line |
| FetchArtifacts | each `artefacts[].url` (see above for what is extracted) |

`Handle.Data` holds `build_id`, `app_id` and `workflow_id`. Never the token or a download URL.
The token goes only to the API origin (`api.codemagic.io`; tests point `Options.BaseURL` at a fake): a log or artifact URL on another
origin is fetched with `httpx`'s credential-free `Download`.

A second attempt of the same job (same app, workflow and branch) dispatched within two minutes of a lost reply is
a second candidate for Reconcile; the hub drops handles that belong to other attempts, so only genuinely
unattributable builds make an attempt `unknown`.

## `⚠ verify` results, checked 2026-11-23 against docs.codemagic.io

Honest status: the official REST pages document only **start build**, **cancel build**, the **artifact** routes and the
**applications** routes. `GET /builds` and `GET /builds/{id}` are not on any official page I could read; their shapes
below come from the vendor's own GitHub discussion (#1941, a Codemagic staff answer) and from third-party clients
that call them. None of it was run against the live service: there is no recorded response, only a fake built from
`testdata/vendor/codemagic/`.

| Item | Result |
|---|---|
| List filters (A6) | `GET /builds` accepts `appId`, `branch` and `tag` as query parameters (third-party clients; not documented). No `workflowId` filter is known, so the workflow is matched on the response. **The list reports a codemagic.yaml workflow as `fileWorkflowId` and leaves `workflowId` null** (vendor staff, discussion #1941): the adapter reads `workflowId`, else `fileWorkflowId`. The list payload shows **no environment variables**, so candidates cannot be narrowed to one attempt: the adapter returns all candidates of the window and the hub applies exactly-one (DESIGN §3.3). Pagination and ordering are unknown; one response is read. DESIGN's `ErrUnsupported` fallback is kept for the cases above. **No contradiction with DESIGN** (its fallback covers this) |
| `buildActions[].logUrl` | Seen in third-party clients and in a note that says each step entry carries `logUrl`, served with the same auth header. Not in official docs. The fixture's name is used. A missing `logUrl` is skipped |
| `artefacts[].url` | Third-party clients read `build.artefacts[]` with `name`, `type`, `url`, `size`. Same status. The build is wrapped as `{"build": {…}}` in the reply, as in the fixture |
| Artifact URL needs the token | **Yes** for Codemagic's own artifact URL: official artifacts page, `GET https://api.codemagic.io/artifacts/{secureFilename}` is called with `x-auth-token`; a public signed URL needs a separate `POST …/public-url` with `expiresAt`. The adapter does not create public URLs (an extra call and a bearer URL). A URL on the API origin gets the token; any other origin is fetched credential-free |
| Cancel 208 | Confirmed by the official builds page: an already finished build answers `208 Already Reported`. A normal cancel's 200 is DESIGN's statement; the page gives no body or code for it. Any 2xx is accepted |
| Status values | The official build-statuses page lists: `initializing`, `queued`, `waiting`, `preparing`, `fetching`, `testing`, `building`, `publishing`, `finishing` (in progress) and `finished`, `failed`, `canceled`, `timeout`, `skipped` (final). This matches DESIGN. The fixture lacks `initializing` and `waiting`; both map to queued |
| Auth header | `x-auth-token` (official) |
| Start body | `appId`, `workflowId` ("as defined in the YAML file"), `branch` or `tag`, `environment.variables` (official). Reply `{"buildId": …}` |
| Probe | `GET /apps/{id}` returns `application._id` and `appName` (official). For codemagic.yaml apps the API does not return workflows, so `Probe` checks the apps, not the workflows |

Risks worth knowing: Codemagic says the builds and applications APIs are a developer preview that "may change
without advance notice", and that a v3 API (`codemagic.io/api/v3`) is replacing v1. This adapter targets v1 as the
fixtures do; I could not fetch the v3 schema. `Handle.URL` is `https://codemagic.io/app/<app>/build/<build>`, the
address of the web UI as I know it, not checked: it is only a link for people.

## Evidence

`go test ./internal/provider/codemagic` runs against an `httptest` fake of the API and of a separate blob origin,
serving the fixtures: trigger, poll, status mapping, cancel 200 and 208, reconcile one, several, none and
unsupported, logs, artifacts (both origins), a hostile zip, and `providertest.Run`. No live call was made.
