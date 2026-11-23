# Xcode Cloud provider (`type: xcode-cloud`)

A **mapped** provider (DESIGN §7.3). It does not run a ciproxy stub: it starts an App Store Connect workflow you
already have, on a branch the hub owns, and reports how that workflow ended. Consequences:

- There is no result file. A green means *the Xcode Cloud workflow passed*. It certifies the manifest job only if you
  set `equivalent: true` for that mapping, and the hub writes a result-cache entry only then (DESIGN §4.5).
- It builds `RefOwnedTip`: the hub pushes `_ciproxy/<run-id>` to the SCM remote before dispatch, and the adapter
  starts the workflow on that branch.
- Logs arrive after the build ends (`LogAfter`): build actions and their issues as text. Artifacts are the build
  actions' artifacts, each zip extracted under `<action>/<archive>/`.
- **Cancel is unsupported.** App Store Connect has no public route to stop a build, so the hub keeps polling and the
  minutes are billed.
- Platform: `macos/arm64` only. Quota: there is no usage endpoint; `billed_minutes` is the sum of the build actions'
  durations as App Store Connect reports them, unrounded.

## Setup

1. In App Store Connect, **Users and Access → Integrations**, generate a **team** API key and download the `.p8`
   file once. Note the **key ID** and the **issuer ID**. Individual keys are not supported: their tokens use a `sub`
   claim, not `iss`.
2. Give the key a role that can read Xcode Cloud products, workflows and builds **and start builds**. Apple's key
   page states that a key's role decides its access but does not name the lowest role for the Xcode Cloud routes
   (checked 2026-11-23), so this is not verified here: start from the role you would use to start a build by hand and
   narrow it after the live smoke.
3. Connect the repository to Xcode Cloud and create the workflow you want to map. Keep the `.p8` out of the repo:
   reference it from config.
4. Config (all three credential values are secret references, DESIGN §2.2):

```yaml
providers:
  - id: xcc
    type: xcode-cloud
    priority: 50
    key_id: env:ASC_KEY_ID
    issuer_id: env:ASC_ISSUER_ID
    private_key: file:keys/asc.p8          # PKCS#8 PEM, EC P-256, as Apple issues it
    ref_sync_timeout: 3m                   # default
    workflows: {example-app/ios: {id: "<ciWorkflow-id>", equivalent: false}}
```

The key of `workflows` is `project/job`. The provider serves only those jobs.

## Finding the workflow IDs

```
ciproxy providers --probe xcc
```

`Probe` lists your products and, under each, its workflows with their IDs and whether they are enabled; a workflow
already mapped in config is marked `mapped as project/job`. Copy the ID into `workflows`. Probe also proves the key
works (a `401` is reported as `auth`).

## Operator duty: keep `_ciproxy/**` out of start conditions

The hub pushes an ephemeral branch `_ciproxy/<run-id>` and starts the build itself (DESIGN §5.4). If a workflow has a
**branch-change start condition** that matches that branch, Xcode Cloud starts a second, uninvited build on every
push. Exclude `_ciproxy/**` from every Xcode Cloud start condition of the mapped repository, or point the hub's
`remote` at a dedicated CI mirror. The adapter cannot check this.

**Xcode Cloud always needs an owned ref**: nothing checks the commit before the workflow's own steps, so the hub builds
only a branch it owns. The project therefore needs `remote.url`, `remote.token` and `ephemeral_refs: true` in the hub
config, and a clean preflight scan. Without them the provider leaves the run's candidates, and a job mapped only to Xcode
Cloud has no eligible provider (it ends `errored (no_provider)`, exit `75`, after `queue_timeout`). Mapping also means the
provider serves only the `project/job` keys in `workflows`; other jobs never go there.

Limits of the safety net, stated plainly: the pre-publication scan is a high-signal filter, not a secret scanner, and the
hub's scrubber catches only credentials it holds and the encodings it knows (see [Security](../security.md)). Xcode Cloud
secrets live in App Store Connect, never in ciproxy.

## Behaviour worth knowing

| Step | What the adapter does |
|---|---|
| Auth | ES256 JWT from the standard library: header `{alg: ES256, kid, typ: JWT}`, claims `{iss, iat, exp, aud: "appstoreconnect-v1"}`, signature the raw 64-byte `R‖S`. Lifetime 18 minutes (Apple's limit is 20), reused for 15, kept only in the adapter value. The key and token go to the API origin only, through `httpx`. |
| Dispatch | `GET /v1/ciWorkflows/{id}/repository`, then poll `GET /v1/scmRepositories/{id}/gitReferences` every 5s until the branch is listed or `ref_sync_timeout` passes. Not indexed in time is a **Definite** failure (nothing was created). Then `POST /v1/ciBuildRuns` with `workflow` and `sourceBranchOrTag`. |
| Reconcile | `GET /v1/ciWorkflows/{id}/buildRuns?include=sourceBranchOrTag&sort=-number&limit=100`, keep builds whose included reference is the owned branch and created since `CreatedAt − 2m` (clock skew; the ref is unique to the attempt). If the page is full and never reaches the window's start it returns `ErrUnsupported` and the attempt becomes `unknown`. |
| Poll | `PENDING` queued, `RUNNING` running; `COMPLETE` + `SUCCEEDED` passed, `FAILED` failed (exit 1), `ERRORED` and `SKIPPED` infra_error, `CANCELED` canceled. An unknown status is an error, not a verdict. `ObservedCommit` is `sourceCommit.commitSha` once present. |
| Artifacts | Each artifact's signed `downloadUrl` is fetched with no credential, unpacked with the §5.6 rules (no absolute paths, `..` or links; 2000 files; 500 MiB expanded, the hub defaults, because the interface carries no cap). A failed fetch removes what it wrote. |

## Assumption A3: ref indexing time is not proven

App Store Connect has to index the pushed branch before a build can name it, and the design assumes that takes less
than `ref_sync_timeout` (3 minutes). **No live smoke was run** for this unit: the adapter was tested only against a
local fake that serves the fixtures in `testdata/vendor/appstoreconnect/`. Until a live smoke records the real lag
(publish one owned ref and time how long until `gitReferences` lists it), raise `ref_sync_timeout` if dispatches fail
with "not indexed".

## `⚠ verify` items, checked against Apple's documentation on 2026-11-23

Source: the App Store Connect API reference at developer.apple.com (its documentation data, fetched on that date;
nothing here was recorded from a live account).

1. **Build-run list: filter and include (DESIGN §7.3 Reconcile, assumption A6).**
   `GET /v1/ciWorkflows/{id}/buildRuns` accepts `filter[builds]` (build IDs), `include` (`builds`, `workflow`,
   `product`, `sourceBranchOrTag`, `destinationBranch`, `pullRequest`), `limit` (max 200), `sort` (`number`,
   `-number`), and `fields[...]`. It has **no filter by source reference or by date**. `include=sourceBranchOrTag`
   does expose the reference (its `name`), so the isolation the design asks for is possible, client-side, over the
   newest page. *Result: not a contradiction.* Reconcile is implemented; `ErrUnsupported` remains the answer when
   one page cannot cover the window.
2. **Git references list.** `GET /v1/scmRepositories/{id}/gitReferences` has no name filter (`limit` max 200,
   `include=repository`). The adapter pages through `links.next` until it finds the branch (at most 25 pages).
   A repository's reference is reached from the workflow by `GET /v1/ciWorkflows/{id}/repository`.
3. **Start a build.** `POST /v1/ciBuildRuns` takes `attributes.clean` and the relationships `workflow`,
   `sourceBranchOrTag`, `buildRun`, `pullRequest`, as the design and the U3.0 fixture say.
4. **Statuses.** `executionProgress` is `PENDING | RUNNING | COMPLETE`; `completionStatus` is
   `SUCCEEDED | FAILED | ERRORED | CANCELED | SKIPPED`. The mapping matches DESIGN §7.3. `cancelReason`
   (`AUTOMATICALLY_BY_NEWER_BUILD | MANUALLY_BY_USER`) is shown as the Detail of a canceled build.
5. **Build actions, issues, artifacts.** Routes `GET /v1/ciBuildRuns/{id}/actions`, `/v1/ciBuildActions/{id}/issues`
   and `/v1/ciBuildActions/{id}/artifacts` exist (`limit` max 200). Actions carry `startedDate` and `finishedDate`
   and no duration attribute, so the adapter computes durations. Artifacts carry `downloadUrl`, `fileName`,
   `fileSize`, `fileType` (`ARCHIVE`, `ARCHIVE_EXPORT`, `LOG_BUNDLE`, `RESULT_BUNDLE`, `TEST_PRODUCTS`,
   `XCODEBUILD_PRODUCTS`, `STAPLED_NOTARIZED_ARCHIVE`). The adapter treats every artifact as a zip; Apple's page does
   not say so, and a non-zip file is an error (`invalid`), not silently dropped.
6. **Token.** Header `alg`, `kid`, `typ`; team-key payload `iss`, `iat`, `exp`, `aud: appstoreconnect-v1`; a token
   whose lifetime exceeds 20 minutes is rejected for most requests. Matches DESIGN §7.3.
7. **`sourceCommit` is documented ambiguously.** The `CiBuildRun.Attributes.SourceCommit` type is described as the
   latest commit of a branch, tag or pull request's source branch, but the attribute's own description says it is
   "only available to builds from pull requests". If it stays empty for branch builds, `ObservedCommit` is always
   empty and the hub's commit guard (DESIGN §3.1 step 3) never fires for Xcode Cloud. This is not a contradiction of
   the design (it already allows an empty value) but it weakens the `RefOwnedTip` protection: **record what a real
   branch build returns in the live smoke.** The fixture field `htmlUrl` differs from Apple's `webUrl`; the adapter
   does not read it.
