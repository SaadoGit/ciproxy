# ciproxy v0.1 — Security model

This is the threat model of `DESIGN.md` §6, written as claims a reader can check. Every claim names the test that
proves it. Tests under `test/security/` run the built `ciproxy` binary as a real hub (and, where a claim needs one,
a real worker) under a temporary `CIPROXY_HOME`; they run in `make gate` (build tag `e2e`):

```
go test -tags e2e ./test/security -count=1 -v
```

Where a claim cannot be reached from outside the binary (a vendor API, a remote push, Docker), the table names the
package test that proves it instead.

## 1. Who is trusted

ciproxy has **one trusted operator**. It is not a multi-tenant service and has no per-user authorization.

- **Every client token is an administrator.** It can submit, cancel and read every run, read every log and artifact,
  probe providers and adjust the quota ledger. Give a client token only to someone you would give the hub's config.
- **A worker executes the operator's code with the operator's secrets.** Anyone with a shell, or with Docker access,
  on a worker machine is inside the boundary: they can read the job's secrets while it runs, and the worker's token.
  Run the worker under a dedicated OS account.
- **Untrusted code is not supported.** Do not point ciproxy at forks or external pull requests. Sandboxing untrusted
  code is a v0.1 non-goal (`DESIGN.md` §9).
- **Hosted CI vendors** (GitHub Actions, Xcode Cloud, Codemagic) are outside the boundary. They receive source only
  as §3 below allows, and never a secret the hub holds.

What a token holder can do:

| Holder | Can | Cannot |
|---|---|---|
| Client token | Everything on the client routes (§5.1 of `DESIGN.md`) | Call a worker route (401) |
| Worker token of provider P | Sync as P; read the bundle, post logs, upload artifacts and post the result of P's live leases, in P's current session | Call any client route (401); touch another provider's lease, or its own lease from a previous session (409 `stale`) |
| No token | `GET /healthz` | Anything else (401) |

## 2. Trust zones and what each receives

Each provider has a trust level from hub config, never self-reported: `local` > `private-vm` (workers) >
`hosted-ci` (every hosted type is capped here). A job runs only on a provider whose trust is at least
`max(project.min_trust, job.min_trust, min_trust of each secret the job declares)`.

| Zone | Receives |
|---|---|
| `local`, `private-vm` (workers) | Source with its full reachable history (as a git bundle), and the hub-held secrets the job declares whose `min_trust` allows the zone |
| `hosted-ci` | Source only for projects whose `min_trust` allows it, published only as `DESIGN.md` §5.4 allows. Never a hub-held secret: `DispatchRequest` carries none |

A secret's `min_trust` defaults to `local`, so a secret reaches a `private-vm` worker only when the operator lowers it.

## 3. Credentials and where each may go

| Credential | Lives | Goes to | Never |
|---|---|---|---|
| Client token | Hub config (`hub.clients`, a secret ref), the client's config | The hub, as a bearer token | A worker; any log; SQLite |
| Worker token | Hub config (`providers[].token`), the worker's config | The hub, as a bearer token | Client routes; another provider's leases; any log; SQLite |
| Hub-held job secrets (`secrets:`) | The secret ref's source (env, 0600 file, or a command) | A worker, inside the sync reply of a lease whose job declares it, over the authenticated channel; then the job's environment | Across the `Provider` interface (no hosted provider); disk at hub or worker; argv; any log; SQLite |
| Hosted provider tokens and keys | Hub config refs | The provider's own API origin only (`provider/httpx.go`): a redirect or a signed download URL on another origin goes through a credential-free client | Another origin; a handle (`Handle.Data`); error text (scrubbed before storing); logs |
| Publication token (`projects.<p>.remote.token`) | Hub config ref | `git fetch` and `git push` of that project's remote, through `GIT_CONFIG_COUNT` / `GIT_CONFIG_KEY_n` / `GIT_CONFIG_VALUE_n` | argv; the remote URL; logs. It only fetches and pushes; provider tokens only dispatch, read and post statuses |
| Hosted secrets | The vendor's own secret store | The generated GitHub stub binds each one only to the step of a job that declares it; checkout uses `persist-credentials: false` | The hub never sees them |

Rules that hold for every credential:

- **Every credential is a secret ref** (`env:NAME`, `file:PATH`, `cmd:COMMAND`). A literal value in config is refused,
  and the refusal does not echo it.
- **`file:` refs must be mode 0600** (no group or other bits), and so must `hub.tls.key`. A wider file is refused at
  start. On Windows, file modes carry no unix permission bits and access is governed by ACLs, which ciproxy does not
  read: **the 0600 check is skipped on Windows**; protect those files with ACLs.
- **Every credential must be at least 6 bytes.** A shorter value cannot be redacted (it would garble ordinary logs),
  so it is refused where it is resolved: at start for tokens and job secrets; for a job secret also when a lease would
  carry it (a `file:` or `cmd:` value can change after start), which ends the attempt `infra_error` naming the secret
  (never its value).
- **Tokens are compared in constant time** (client tokens directly, worker tokens over their SHA-256), so neither
  content nor length leaks through timing. This is a property of the code (`internal/hub/api.go` `client`,
  `internal/provider/worker/worker.go` `auth`), checked by reading, not by a test.
- **The job's environment is built, not inherited**: a fixed base list (`PATH`, `HOME` and the like), `CI=true`, the
  job's `env`, and its declared secrets. Nothing else of the worker's environment reaches the job, so a secret in the
  worker's environment, or an undeclared hub secret, never reaches a job that did not declare it.
- **Docker jobs** receive secrets as `-e NAME` with the value in the docker client's environment, never in argv. The
  value is visible in the container's metadata (`docker inspect`) until `--rm` removes it: inside the declared boundary.

## 4. Transport

- Every route except `GET /healthz` needs a bearer token (§1 table).
- Every lease route also needs the worker's current session epoch in `X-Ciproxy-Session`. A worker that says hello
  with a newer boot ID starts a new session: everything from the old one is refused with `409 stale`, its live
  leases end `lost`, and a hello from an older boot is refused with the current boot ID.
- **A non-loopback `hub.listen` is refused** unless `hub.tls.cert` and `hub.tls.key` are set, or `insecure_listen: true`
  says the operator protects the link another way (a VPN or an overlay network). An empty host (`:7878`) binds every
  interface and counts as non-loopback.
- The server never holds a response longer than 25s (a worker sync 10s), and a request it cuts short because it is
  stopping answers `503 unavailable`, never an empty `200`: a worker must not count it as a successful sync and move
  its self-fence deadline (I6).
- The client never follows a redirect from the hub: following one would send the token elsewhere.

## 5. Artifacts and files

- Artifacts are attempt-scoped (`artifacts/<attempt>/…`) and every artifact read and write, on hub and worker, goes
  through `os.Root`. An upload or download path must be a clean relative path: no `..`, no absolute path, no
  backslash, no drive letter, no NUL. Symlinks are not collected; zip extraction refuses absolute paths, `..` and
  links, and stops at `limits.artifact_max_mb` of expanded bytes or 2000 files.
- `ciproxy-result.json` is never uploaded or served as an artifact.
- `init --local` writes `config.yaml` and two generated tokens (32 hex characters from `crypto/rand`) as 0600 files in a
  0700 `secrets/` directory; the config refers to them with `file:` refs. It never prints a token and never
  overwrites.

## 6. Scrubbing, and what it does not catch

`scrub` replaces each secret value with `***`, in its raw form, its URL-encoded forms, and its standard and URL-safe
base64 forms (at every alignment, padded or not). It is a streaming filter: a value split across writes, or across
log posts, is still caught, because the redactor holds back a possible prefix until it can decide.

It runs twice:

1. **At the worker's output pipe**, with the job's own secrets: a declared secret never leaves the worker in a log post.
2. **At the hub's log sink**, with the job's secrets again plus every credential the hub holds (client tokens, worker
   and hosted provider tokens and keys, publication tokens), for every log, hosted logs included.

Stated limits:

- **Other encodings and transformed values are not caught**: hex, reversed, split by the job into pieces that are each
  printed apart, compressed, encrypted, a prefix or suffix printed alone, or any value the job derives.
- **Values under 6 bytes cannot be configured at all** (§3).
- The worker does not know the hub's own tokens. A job that prints one (it would have to read the worker's token
  file, inside the boundary) leaves it in the worker's local spool until the job ends; the hub redacts it from the
  stored and served log.
- The scrubber protects logs. Artifacts are the job's own files and are not scrubbed.

## 7. The preflight is a filter, not a scanner

Before the hub pushes a hub-owned ref for a hosted provider (`DESIGN.md` §5.4), it scans the blobs and commit messages
not yet on any branch of the remote for: the exact values of every configured secret and provider token; about ten
high-signal token shapes (private-key headers, AWS access keys, GitHub and Slack tokens and the like); and a filename
denylist (`.env`, `*.pem`, `*.p8`, `*.p12`, `id_rsa*`). More than 200 unpublished commits or 256 MB of new blobs
blocks the push. A hit sets `push_block`: providers that need the push leave the run's candidates, workers stay.

It is a **high-signal filter, not a secret scanner**: it does not find arbitrary credentials, high-entropy strings or
encoded values. `--skip-preflight` overrides it per run. It runs only when ciproxy itself would publish source; source
that reaches a vendor through a branch the operator pushed is the operator's.

## 8. Containment and its declared limits

| Platform | What holds | Limit |
|---|---|---|
| Unix native | The job runs in its own process group (`Setpgid`; Linux adds `Pdeathsig`). Cancel is `SIGTERM` to the group, 10s grace, then `SIGKILL`; a lease fence is `SIGKILL` at once | **A process that calls `setsid` (or double-forks into a new session) escapes the group** and survives cancel and fence. Use container mode for strict isolation |
| Windows | The process starts suspended, joins a Job Object with `KILL_ON_JOB_CLOSE`, then resumes; if assignment fails it is terminated unresumed. A dead worker's handle closes and the tree dies | None declared beyond the boundary of §1 |
| Docker | Containers are labeled `ciproxy.worker` and `ciproxy.attempt`; kill is `docker rm -f` by label until none remain | Secret values are visible in container metadata until `--rm` removes the container; anyone with Docker access is inside the boundary |
| Worker restart | The journal (`work/leases.json`) records each job's group, leader start time and container label; at start the worker removes its containers and kills a journaled group only when its leader is gone or matches the journal | A container whose creation finishes after the sweep is removed by the next start's sweep |

## 9. Operator duties

- Keep client tokens to administrators; run each worker under a dedicated OS account; never run untrusted code.
- Exclude `_ciproxy/**` from every push-triggered workflow and from every Xcode Cloud start condition. Where that cannot
  be guaranteed, point `remote` (and the provider's repository) at a dedicated CI mirror, or leave `ephemeral_refs` off
  so unpublished commits stay on workers.
- Give the publication token contents read/write on that one repository only, and the dispatch token only what
  dispatch needs (GitHub: actions write, statuses write). ciproxy never widens a token to make a push pass.
- Set `min_trust` on projects whose source must not reach hosted CI, and on secrets that must not reach a `private-vm`
  worker (the default is `local`).
- Serve a non-loopback hub over TLS; `insecure_listen: true` is for a link already protected another way.
- On Windows, protect `file:` secret refs and `tls.key` with ACLs (the 0600 check does not run there).
- Do not print secrets on purpose: the scrubber is a safety net with the limits of §6.

## 10. Residual risks

From `DESIGN.md` §10, as they bear on security:

| # | Risk | Handling |
|---|---|---|
| R4 | `setsid` escapes containment on Unix native jobs; Docker metadata shows secret values | Declared boundary (§1); container mode and a dedicated account mitigate |
| R6 | An owned `_ciproxy/<run-id>` ref can be left on the remote, at the recorded commit, in two narrow races | ciproxy never deletes a ref it does not own, or one that moved (I7); the leftover is visible and removable by hand |
| R1, R2 | A vendor creates a build after the reconcile window, or a list endpoint cannot isolate one build | Cost is minutes (`retry: infra` jobs only) or an `unknown` attempt for the operator; no secret or source exposure beyond §2 |
| R5 | A hub restart longer than 45s kills running worker jobs | The safe direction of I6 |

## 11. Claims and the tests that prove them

`test/security` tests run the built binary; the others are package tests of the code that enforces the claim.

| # | Claim | Test |
|---|---|---|
| A1 | `GET /healthz` answers without a token | `test/security` `TestAuthz_Matrix/healthz_is_open` |
| A2 | Every client route refuses no token, a wrong token, an empty or non-`Bearer` header, and every worker token, with `401 unauthorized`; a refused cancel changes nothing | `TestAuthz_Matrix/client_routes` |
| A3 | The sync route refuses no token, a wrong token and a client token with `401` | `TestAuthz_Matrix/sync_route` |
| A4 | Every lease route (bundle, logs, artifacts, result) refuses no token, a wrong token and a client token with `401`; another worker's token, the owner's token without a session, with a non-current session, or with a malformed one, and the owner's token on another provider's lease, with `409 stale` | `TestAuthz_Matrix/lease_routes` |
| A5 | Refused worker requests change nothing: the lease's log starts at offset 0, it holds only the artifact its owner uploaded, and it finalizes once | `TestAuthz_Matrix/refused_requests_changed_nothing` |
| A6 | After a hello with a newer boot ID, the old session's sync, lease routes and result get `409 stale` with the current boot ID; a hello from the older boot is refused; the old lease ends `lost` and is never sent again | `TestAuthz_StaleSessionAfterNewHello` |
| A7 | Tokens are compared in constant time | By reading: `internal/hub/api.go` `client`, `internal/provider/worker/worker.go` `auth` |
| A8 | No response is held longer than 25s (run view, log follow); a sync at most 10s | `TestHold_NeverPast25s`; `internal/hub` `TestLog_FollowCapsAt25sAndResumes` |
| A9 | A held sync cut short by a stopping hub answers `503`, never `200` | `TestShutdown_HeldSyncAnswers503`; `internal/hub` `TestAPI_CanceledLongPollAnswers503`; `internal/workerd` `TestWorker_503DoesNotMoveDeadline` |
| N1 | A non-loopback `listen` (`0.0.0.0`, `:port`, `[::]`, a routable address) is refused without TLS; TLS or `insecure_listen: true` lets it through | `TestListen_NonLoopbackRefusedWithoutTLS`; `internal/config` `TestConfig_NonLoopbackNeedsTLS` |
| F1 | A `file:` secret ref readable by group or others is refused by hub, worker and client, without printing the value (unix) | `TestSecretRef_FileMustBe0600`; `internal/config` `TestResolve_File` |
| F2 | The hub refuses a `tls.key` readable by group or others; with a 0600 key it serves TLS only, and a client with `client.ca` reaches it (unix) | `TestTLS_KeyMustBe0600AndServesTLS` |
| F3 | `init --local` writes 0600 config and tokens in a 0700 directory, never prints a token, puts none in `config.yaml`, and never overwrites | `TestInit_LocalWritesPrivateFiles` |
| T1 | An artifact upload cannot write outside the attempt's directory (`..`, `%2e%2e`, `%2f`, `%5c`, backslash, absolute, drive letter, NUL); `ciproxy-result.json` cannot be uploaded as an artifact | `TestArtifacts_TraversalRefused/worker_upload`; `internal/fsstore` `TestArtifacts_PutConfinedAndCapped` |
| T2 | An artifact download cannot read outside the attempt's directory (the same forms, aimed at the client token file); `ciproxy-result.json` is not served | `TestArtifacts_TraversalRefused/client_download`; `internal/fsstore` `TestArtifacts_ReadRejectsSymlinkEscape` |
| T3 | Zip extraction refuses zip-slip, links and bombs | `internal/fsstore` `TestExtract_RejectsZipSlipLinksAndBomb` |
| C1 | No credential (client, worker and hosted tokens, job secrets) appears in any process's argv while a job that uses them runs | `TestCredentials_AbsentEverywhere/argv_while_the_job_runs` |
| C2 | No credential appears in any file of the hub's home other than its token files (SQLite, its WAL, stored logs, repositories), during and after a run, nor in a provider's stored `last_error` | `TestCredentials_AbsentEverywhere/hub_files_while_the_job_runs`, `/hub_files_after_stop`; `internal/hub` `TestStore_NoCredentialInHandleOrError` |
| C3 | No credential appears in the output of the hub, the worker, or the client (`run`, `run --attach`, `status --json`, which carries the handles, `providers --json`) | `TestCredentials_AbsentEverywhere/outputs` |
| C4 | A hub-held secret is never on disk at the worker (spool included), and after the job no file the worker keeps holds any credential but its own token file | `TestCredentials_AbsentEverywhere/worker_files_while_the_job_runs`, `/worker_files_after_stop` |
| C5 | The job's environment holds its declared secret only: not an undeclared hub secret, nothing of the worker's own environment, no hub credential | `TestCredentials_AbsentEverywhere/public_log` (`ENV`, `ENVSCAN` lines); `internal/execjob` `TestRun_OnlyAllowlistedEnv` |
| C6 | A hosted credential goes only to its provider's API origin; a redirect or signed URL elsewhere carries none; error text holds neither | `TestCredentials_AbsentEverywhere/hosted_credential_path_was_used` (through a refusing proxy); `internal/provider` `TestHTTP_OriginMatching`, `TestHTTP_OffOriginRedirectAndDownloadCarryNoCredential`, `TestHTTP_ErrorTextNeverHoldsTheTokenOrASignedURL` |
| C7 | The publication token reaches git only through `GIT_CONFIG_*`, never argv or the URL; a remote URL with credentials is refused | `internal/hub` `TestRef_TokenNeverInArgvOrURL`; `internal/gitx` `TestRemote_URLWithCredentialsRefused` |
| C8 | Docker jobs carry secret names, not values, in argv | `internal/contain` `TestDockerRun_ArgvCarriesNamesNotValues` |
| C9 | Generated GitHub stubs bind a hosted secret only to a job that declares it | `internal/stubs` `TestInit_SecretsScopedToJob` |
| C10 | A literal credential in config is refused without being echoed | `internal/config` `TestConfig_LiteralCredentialRefusedWithoutEcho` |
| S1 | A secret printed raw, base64 or URL-encoded is `***` in the public log, and a declared secret never leaves the worker in a log post | `TestCredentials_AbsentEverywhere/public_log`, `/split_across_log_posts`; `internal/scrub` `TestScrub_Base64AndURLEncodedForms` |
| S2 | A hub credential split across two log posts is redacted whole, end to end | `TestCredentials_AbsentEverywhere/split_across_log_posts`; `internal/fsstore` `TestLog_SecretSpanningPosts` |
| S3 | A secret under 6 bytes never reaches a worker: a hub whose config resolves to one refuses to start, and one that shrinks later (a `file:` or `cmd:` source) ends its leg errored; both name the secret without its value | `TestSecret_ShortValueNeverReachesAJob`; `internal/config` `TestConfig_ShortSecretRefused` |
| Z1 | A secret goes only to a zone its `min_trust` allows: a `private-vm` worker never receives a `local` secret, and its job ends `no_provider` | `TestSecret_MinTrustKeepsSecretOffLowerZone` |
| P1 | The preflight blocks a push that carries a configured secret value, a private key, a denylisted file name, or a secret in a commit message, scanning merges and binaries; a hit keeps workers eligible | `internal/hub` `TestScan_BlocksConfiguredSecretValue`, `TestScan_BlocksPrivateKeyAndDenylistedFile`, `TestScan_BlocksSecretInCommitMessage`, `TestScan_CoversMergeAndBinaryBlobs`, `TestScan_HitKeepsWorkersEligible`; `internal/secretscan` |
| P2 | The hub deletes only refs it recorded creating, and only at the recorded commit (I7) | `internal/hub` `TestRef_MovedRefNotDeleted`, `TestRef_JanitorIgnoresUnownedRefs`; `internal/gitx` `TestRemote_DeleteIfAtIsLeased` |
| K1 | Cancel and fence kill the job's whole tree (grandchildren included) | `internal/contain` `TestContain_TimeoutKillsGrandchild`, `TestContain_FenceKillsWithoutGrace`; `internal/workerd` `TestWorker_SelfFencesAtLocalDeadline` |

Dependencies are checked with `govulncheck` (`go run golang.org/x/vuln/cmd/govulncheck@latest ./...`) before a release.
