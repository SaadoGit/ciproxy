# ciproxy v0.1 — Reconciliation of the Round 2 reviews (final)

Inputs: `v1-design.md`, `v1-plan.md`, `review-astra.md` (**A**), `review-neon.md` (**N**), `BRIEF.md`.
Outputs: `DESIGN.md` (sections `§`) and `IMPLEMENTATION_PLAN.md` (units `U`, checkpoints `C`).
Verdicts: **Accepted** (as proposed) · **Modified** (intent kept, mechanism changed) · **Deferred** (v0.2) · **Not adopted**.

## 1. Coordinator decisions

| # | Decision | Where it lands |
|---|---|---|
| D1 | Windows worker stays in v0.1, with suspended start → Job Object → resume from day one | §6.4, U2.3a; assumption A5 is deleted, not tested for |
| D2 | `PowerController` and plugin `wake`/`sleep` cut from v0.1 | §3 has no optional interface; §8 keeps it additive for `azure-vm` |
| D3 | Verified vendor facts adopted, `⚠ verify` removed for them | §7.2 (`return_run_details` primary, run-name fallback), §7.3 (no cancel route, commit checked in `Poll`), §7.4 (body shape, cancel 200/208) |
| D4 | Engineering call on `external` | Section 2 below |
| D5 | M0 defaults pinned | `go.yaml.in/yaml/v3`, `Apache-2.0`, `github.com/ciproxy/ciproxy`; M0 no longer blocks on the owner |
| D6 | Minimum Go raised from 1.24 to 1.26 (orchestrator, at M0) | Every `modernc.org/sqlite` release since v1.48 (April 2026) and current `golang.org/x/sys` declare `go 1.25`/`1.26`, and Go 1.24 is past end of support. Keeping 1.24 would pin year-old drivers that `govulncheck` (M4) would flag. `go.mod` says `go 1.26`; CI uses the latest 1.26 and 1.27 patch releases. |
| D7 | Module path renamed to `github.com/SaadoGit/ciproxy` (owner, before going public) | The D5 path named a GitHub organization nobody owns, so `go install` and the generated stubs' release and source URLs could not resolve, and whoever registered the name would have controlled them. The module path, `internal/stubs` URLs, stub fixtures and docs now use the repository's real home. Commits before the rename cannot be installed as `source@REV` under the new path. |

Facts not on the coordinator's verified list keep a `⚠ verify` tag in §7 (billing multipliers, the two list endpoints used by `Reconcile`, Codemagic log and artifact field names).

## 2. The `external` plugin protocol: implement in v0.2, design now

**Call: v0.1 ships no plugin runner.** The protocol is written down as a draft (§8.1), `type: external` is a reserved config value that fails validation with a clear message, and v0.1 builds the two things that make v0.2 cheap: JSON-tagged provider DTOs and a shared conformance suite (`internal/provider/providertest`).

| Weighed | Finding |
|---|---|
| Contract maturity | This round changed `Provider` in four places (`Reconcile`, `Error.Definite`, `RefNeed`/`LogMode`, the typed result). A wire protocol published in v0.1 would freeze the version that just failed review and force a `v:2` within one release. |
| Recovery | One process per operation, killed on timeout during `dispatch`, is exactly the ambiguous-dispatch case of A3. A plugin would be the only provider type able to double-run a job until it implements `reconcile` and passes the same tests. |
| Host trust | A plugin runs as the hub's OS user with resolved credentials and reports artifact paths. That needs its own trust statement and tests (config scoping, confinement to the artifact directory). Small, but new attack surface with no v0.1 caller. |
| Extensibility lost | Little. A built-in provider is one package plus one registry line, and the brief asks to *design* the protocol, which §8.1 does. Users who cannot recompile wait one release. |
| Entry criteria for v0.2 | All four built-in adapters pass `providertest` (lost dispatch reply, restart mid-dispatch, cancel then terminal, download retry on the same handle). The `external` adapter must then pass the same suite through the example plugin. |

## 3. Astra

| Finding | Verdict | Resolution |
|---|---|---|
| B6 long-poll | Accepted | One held sync per session, reply always computed from durable state, so a lost reply is harmless. Assign wake-up and log flush are measured separately at C2 (§5.2). |
| B4 HRW + `spill_after` | Accepted | Spill clock runs from `runnable_at` and restarts on requeue; the scheduler arms a timer for the next deadline; quota is admitted for the selected platform inside the claim transaction (§4.3). |
| Remote refs: drop the uniform rule | Modified | One namespace, three needs: `RefReachable` (GitHub: no push if any user branch contains the commit), `RefTip` (stub-guarded: an exact user tip may be reused), `RefOwnedTip` (unguarded mapped workflows build hub-owned refs only). Publication credential is separate from dispatch credential; a rejected push sends the run back to workers (§5.4). |
| 1 Exactly-once transitions | Accepted | All state changes are named `store` transactions with compare-and-set on the expected state; unique index for one live attempt per leg; finalize bills once and is a no-op on replay; pragmas ride the DSN (§4.1). |
| 2 Fenced leases | Accepted | Session epoch per worker, lease-scoped calls carry it, stale calls get `409`. Worker self-fences on a monotonic deadline that always precedes the hub's expiry (§5.2). |
| 2 Artifact staging | Modified | No staging and rename. Logs and artifacts live under the attempt ID forever; the leg points at the winning attempt. Crash-safe by construction (§5.6). |
| 3 Ambiguous dispatch | Accepted | Intent row precedes the call. `Reconcile` returns candidate builds; the hub applies one exactly-one rule for every adapter. Unresolvable ⇒ attempt `unknown`, no redispatch. Poll, log and download failures retry on the same handle (§3.3). |
| 4 DAG before cache, precedence | Accepted | Cache is consulted when a leg becomes runnable, never at submit for a blocked leg. Cancel wins the run state; canceled attempts are observed until physically terminal and billed; unsolicited vendor cancel ⇒ `errored`, not retried (§4.2). |
| 5 What a cached green certifies | Modified | Stronger than verification: the hub computes manifest and hashes from the anchored commit, the client sends neither. Key covers the effective job; mapped workflows are cached only with `equivalent: true`; `retry: never` forces `dedupe: false`; default workspace is `clean` with declared caches kept; an expired artifact is a miss (§4.5, §5.3). |
| 6 Durable bundle readiness | Accepted | `source_state` gates leg creation, so no lease can exist before the pin. `submission_id` is unique; a replay returns the original run and supersedes nothing. Supersede is applied at readiness, by run ID order (§5.3, §4.6). |
| 7 One durable ref owner | Accepted | `remote_refs` row per run written before the push; create and delete are server-side compare-and-set; deletion waits for the run and every attempt to be physically terminal; the janitor walks owned rows only (§5.4). |
| 8 Quota is admission control | Accepted | Admission inequality tested as such, overage shown; `reserved_period_start` persisted, released once; billed minutes book to the period of `finished_at` (§4.4). |
| 9 Redacted log offsets | Accepted | `raw_input_offset` and `public_log_bytes` are separate cursors; the hub acknowledges only raw bytes whose redacted form is on disk; restart truncates to the cursor and the worker replays from its spool (§5.5). |
| 10 Credentials at point of use | Accepted | Per-job secret expressions in stubs, `persist-credentials: false`, job env built from an allowlist, origin-pinned HTTP client with credential-free downloads, no credential in handles or errors, `os.Root` for artifact IO, expanded-size cap. Docker metadata and shared worker account are declared boundary, not fixed (§6). |
| 10 Scan gaps | Modified | Preflight scans every new blob (`rev-list --objects`), not patches, which covers merges and binaries (§5.4). |
| 11 Containment before execution | Accepted | Windows suspended start, fail closed; Docker labels and label-based reconcile; Unix sweep verifies leader start time before killing a journaled group (§6.4). |
| 12 Hosted result fidelity | Accepted | `ciproxy exec` writes `ciproxy-result.json`; the hub refines the vendor phase from it for every stub-based provider; exit 86 is no longer a signal; mapped workflows report exit `1` (§3.2). |
| S1 Vertical slice before freeze | Accepted | `gitx` and the hub side of the worker protocol move into M1; U1.10 proves submit → bundle → lease → result and a lost dispatch reply across a restart; contracts freeze at C1, after the proof. Registry is orchestrator-owned everywhere. |
| S2 No mechanical triggers | Accepted | Line budgets advisory, allowlist covers direct dependencies, R6 only for observable contracts and trust boundaries, every piece of in-memory state has a named owner (plan W1–W7). |
| S3 Defer plugin and power control | Accepted | Section 2 and D2. |
| S4 One gate, labeled evidence | Accepted | `make check` (fast) and `make gate` (adds tagged e2e, once); `go test -c ./internal/store` on all five targets; evidence reported as executed, cross-built or not run. |
| S5 Bootstrap the hosted smoke | Accepted | Stub template has an install mode `source@<rev>` used until the first release exists; vendor facts become fixtures. |

## 4. Neon

| Finding | Verdict | Resolution |
|---|---|---|
| 1.1 Cap `follow`/`wait` | Accepted | Server never holds a response longer than 25s and never after the first byte; `X-Ciproxy-Complete`; the client reconnects by offset (§5.1, §5.5). |
| 1.1 Scheduler must not block | Accepted | The scheduler only ranks and claims. `Dispatch`, git and vendor IO run on the attempt goroutine or the source task (§4.1, W5). |
| 1.2 Platform chosen before quota | Accepted | A candidate is a `(provider, platform)` pair; the cheapest admitted platform is chosen before ranking (§4.3). |
| 1.2 `spill_after` 15s | Accepted | Default 60s. Per-job override not added: one knob until evidence asks for two. |
| 1.2 Weight tie-breaker | Accepted | Order is `over_threshold, priority desc, weight asc, hrw desc`. |
| 1.3 Premature ref deletion | Accepted | Same fix as A7. |
| 1.3 Preflight on a bare repo | Accepted | Fetch remote heads first, then scan `--not --remotes=origin`. The same fetch answers reachability. |
| 1.3 Reused-branch race | Accepted | Covered by the guard rule of `RefTip` and `RefOwnedTip`. |
| 2 `publish` example | Accepted | The example packs and pushes in one job; `after` is ordering and gating only (§2.1). |
| 2 `client:` block, `cancel`, `run --attach`, `--json` | Accepted | §1, §2.2. Group logs carry a `[job] ` prefix. |
| 2 `init --local`, startup probe, seeding | Accepted | Loopback bootstrap with generated tokens; static status seeded from config, all hosted providers probed at start (§4.3). |
| 2 Timestamped `tx` refs | Accepted | `refs/ciproxy/tx/<unix_s>-<rand>` (§5.3). |
| 2 Stub size, `restore_key` | Accepted | Budget ~60 lines per stub; one cache step per job with a prefix restore key (§7.2). |
| 2 Xcode Cloud and Codemagic facts | Accepted | D3. Codemagic reads its YAML from the built branch: documented as `invalid` on branches without the stub. |
| 2 Provider-interface leaks | Modified | `LiveLogs` becomes `LogMode` (`push`, `after`, `live`), so the worker needs no idle `StreamLogs`. The two `external` leaks are fixed in the §8.1 draft. |
| 3 U2.3 split, `exec.go`, U3.0, U3.7 | Accepted | U2.3a (`contain`, `sysload`) and U2.3b (`workerd`); the hub half of Neon's U2.3a is U1.9 because the slice needs it. `cli/exec.go` is in U2.2. U3.0 freezes the stub contract. U3.7 owns the hosted hub tests. |
| 3 W1, W3, W5, W6, W7 | Accepted | YAML path pinned; spec gaps closed in `DESIGN.md`; scheduler rule added; "project-defined interface"; hygiene script allows loopback and documentation ranges, catches private and carrier-grade ranges. |
| 3 W4 metric and hub budget | Modified | Metric defined, hub raised to 1300, but advisory (A-S2): the watchdog asks a question at +50%, it does not stop the unit. |
| 3 Missing tests | Accepted | Every test named by either reviewer is in the acceptance tables. |
| 3 Dogfood fixture | Accepted | U4.4 starts an ephemeral hub and worker under `CIPROXY_HOME`. |
| Cut 10 `PowerController` | Accepted | D2. |
| Cut 11 Windows worker | Not adopted | D1. The risk it removed is closed by construction instead. |
| Cut 12 Worker `StreamLogs` wait | Accepted | Through `LogMode`. |

## 5. Architect's own changes, forced by the fixes (not yet seen by a reviewer)

| Change | Why |
|---|---|
| Client sends neither manifest nor hashes; legs are created by the hub at source readiness | Removes the trusted-client question and the lease-before-bundle race with one rule. Cost: a new commit always uploads its (small, incremental) bundle before a cache hit returns. |
| New leaf packages `fsstore`, `contain`, `workspace`; worker HTTP routes live in `provider/worker` | Each owns one piece of state named by the reviews (files on disk, process trees, checkouts, sessions) and lets parallel units stay in separate packages. |
| `RefNeed` replaces `Transport` | The hub resolves source references with no branch on provider type. |
| Preflight scans blobs instead of patches | Simpler code, closes the merge and binary gap. |
| Default `workspace: clean`, `retry: never` implies `dedupe: false`, secrets under 6 bytes refused | Defaults that cannot produce a false green or an unredactable secret. |

## 6. What remains open

Nothing architectural is contested between the reviewers. Three items are evidence gaps, not disagreements: the two list endpoints `Reconcile` uses on Xcode Cloud and Codemagic (if either cannot identify one build, that adapter returns `ErrUnsupported` and the attempt becomes `unknown`, which is already the designed safe path), Xcode Cloud ref indexing time (A3, live smoke only), and the Windows resume call on real runners (U2.3a, executed natively in CI).

## 7. C1 fold-back: what M1 changed or settled in the provisional contracts

Everything below was decided while building M1 (units U1.0–U1.10) and is folded into `DESIGN.md` where it changes a contract. From C1 on, these contracts change only through R6.

### Contract changes (now in DESIGN)

| # | Change | Where | Why |
|---|---|---|---|
| D6 | Minimum Go 1.26 | §1 pins, `go.mod` | Current `modernc.org/sqlite` and `x/sys` need it; Go 1.24 is past support |
| D7 | Registry is `internal/provider/registry`, not `provider/registry.go` | §1 layout, §3 | It imports the adapters, which import `provider`: a cycle otherwise |
| C1-1 | Index `attempts_external (provider_id, external_id)` and `store.ExternalIDOwners` | §2.3 | §3.3 drops reconcile candidates owned by another attempt; a scan cannot cover every owner |
| C1-2 | Hub IDs are monotonic within the process, seeded from the newest run ID | §2.3 | Same-millisecond IDs (always under a test clock) must still sort by creation: supersede and FIFO depend on it |
| C1-3 | `wire.Result.Artifacts` on the worker result POST; absent ⇒ `incomplete` | §3.2 | A refused upload must not yield a cached green |
| C1-4 | Vendor `passed` + result file `failed`/`timeout` ⇒ `failed`; + `sha_mismatch` ⇒ `infra_error` | §3.2 table | The table left the case open; a stub that swallows `exec`'s exit would otherwise be a false green |
| C1-5 | `POST /v1/leases/{id}/logs?offset=N&complete=1` is the worker's final log post | §5.1, §5.5 | Bytes the hub's redactor holds back exist only on the worker; the result POST cannot flush them |
| C1-6 | `SendLease`/`RenewLease` never lower `lease_expires_at` | §5.5 | An older, released sync's reply can be computed after a newer one (I6) |
| C1-7 | `503 unavailable` (`wire.CodeUnavailable`) for a request the hub cuts short while stopping, on worker and client routes | §5.1 | The slice proof (U1.10) found held syncs answering an empty `200` on shutdown: a worker would count it as a successful sync and move its self-fence deadline (I6) |
| C1-8 | `wire.ArtifactList{attempt, artifacts:[{path, size}]}` is the body of the artifacts list route | §5.1 | It existed only as a hub-private type |

### Settled where DESIGN was silent (no contract text changed)

| Area | Decision |
|---|---|
| Vocabularies | Run/leg/attempt states, reasons, err classes live in `wire` (client and store share one definition). `wire.ErrClass` adds `source_mismatch` and `setup` to the five adapter classes |
| Manifest | `Job.Name` carried in the effective job (and its hash). Built-in defaults: `timeout 30m`, `workspace clean`, `retry infra`, `min_trust hosted-ci`, `dedupe true`. `retry: never` silently forces `dedupe false`. `container` implies `requires.docker`. Job and group names `[A-Za-z0-9][A-Za-z0-9_-]*` (they become workspace path segments). `InputHash` layout: sha256 of `"v2" 0 project 0 job 0 jobHash 0 scopedTree` |
| Config | A hosted provider above `hosted-ci` is an error (not clamped). Every credential (`token`, keys, `secrets.*`, `remote.token`) must be a ref, and every resolved credential under 6 bytes is refused. `file:` refs are relative to the config home; `cmd:` has a 30s timeout. `commit_status.provider` must be a `github-actions` provider. Durations accept a `d` suffix |
| Store | Times are `time.Time`, unix seconds in SQLite, zero = NULL. A stale fenced result only records `err_msg`; the leg's own outcome stands. Supersede counts only a *ready* newer run. Retention never deletes a run with a live attempt, and deletes cache entries of the runs it deletes. An `unknown` attempt bills its own reservation as an estimate. `SendLease` refuses a cancel-requested attempt (its claim-time expiry finalizes it lost). Leg `failed (timeout)` when the timeout backstop cancel ended it |
| Router / quota | Provider ID breaks ties after `hrw`. Empty os/arch in `requires` matches any. `Est` rounds up to whole minutes like `Billed` |
| gitx | The user's working tree is read with the user's git config (`IsDirty`, `Snapshot`); hub and worker repositories are hermetic. `PinIfPresent` pins without a bundle (§5.3 step 4). Empty-bundle case falls back to a full bundle |
| scrub / fsstore | Artifact caps (bytes, 2000 files) apply to an attempt's total, on upload as well as unzip. Overlapping secret matches merge into one `***` |
| Worker protocol | The result route finalizes the attempt; the hub runner treats its own later `ErrStale` (finalize or `MarkDispatched`) as done. Sync hold ≤ 10s (`wire.SyncHold`) — the I6 margin is 60 − 45 = 15s. Foreign leases answer 409, not 403. A reply whose only news is cancels the worker already listed is held. Worker-backed providers are recognised by `Info.Ref == RefNone`, never by type |
| Hub | A dispatch with no successful `Reconcile` answer in the window is `unknown`, never "not created". `queue_timeout` errors a leg only when no provider passes the filters. Every finalize of a metered provider passes the billing period, `unknown` included. Wall time falls back to stored `started_at` when the vendor omits it. An undefined secret name fails the run with `manifest`. The janitor removes files by retention age only and keeps any file an unexpired cache entry serves |
| Smoke | M1 smoke token is `test-token-0`, not `test` (the 6-byte rule) |
| Client (M2) | A `409 stale` on `PUT …/bundle` means the run was superseded (or ended) while pending: the CLI reports it as superseded (exit 79), not as an upload failure (slice finding F3) |

### Advisory size (W4) at or above +50%, with the answer to "what is it doing that the design did not expect?"

| Package | Lines / budget | Answer |
|---|---|---|
| store | 1560 / 650 | ~420 lines are U1.0's types and signatures; the rest is 41 methods (the transitions beyond §4.1 the design implies: health, workers, retention), SQL text and scanners for 8 row types |
| config | 652 / 300 | Types for every block of §2.2 (providers are the union of four types' keys), per-key validation with field paths, three secret-ref schemes with the 0600 check, defaults |
| fsstore | 496 / 250 | Log cursor healing (`ApplyChunk`), symlink-safe artifact walk, caps on upload and unzip, single-file removal |
| provider/worker | 990 / 400 | Sessions and held syncs, five fenced routes, log intake through the redactor, result → outcome mapping, the adapter; the review added the upload re-check, the 5xx log and the `Changed` hook |
| mock (test only) | 447 / 200 | The fault knobs the hub's recovery tests need |
| hub | 1944 / 1300 | +49.5%, just under the line; no dead code found by the reviewer |

## 8. M2 design-change notes (R6)

### R6-1 (approved by the watchdog at `1724a6e`; implemented): a `lost` attempt is a `transient` infrastructure failure

| | |
|---|---|
| Contract touched | §4.2 leg state machine (the retry exclusion rule) and the value of `attempts.err_class` on `lost` attempts |
| Today | `ExpireLease` and `WorkerHello` finalize a lost attempt with an empty `err_class`. §4.2: "the second excludes the first provider unless it is the only eligible one and the class was `transient`". A lost attempt therefore never qualifies |
| Failure (U2.5, `TestE2E_KillWorkerMidJobRetriesOrErrors/single_worker`) | The default `init --local` topology has one worker. `kill -9` of it mid-job, then a restart: the new hello finalizes the attempt `lost`, the retry excludes the only provider, and the leg sits queued with a healthy idle worker until `queue_timeout` (30m), then ends `errored (no_provider)`, exit 75 — a hang and a misleading reason |
| Change | `ExpireLease` and `WorkerHello` record `err_class = transient` on the attempts they finalize `lost`. §4.2's bullet then reads: "…unless it is the only eligible one and the class was `transient` (a `lost` attempt — lease expiry or a new worker session — is `transient`)" |
| Why it is safe | Only `retry: infra` jobs are retried at all, and they declare themselves safe to run twice (§2.1). At most two attempts per leg is unchanged. `retry: never` still ends `errored (outcome_unknown)` |
| Tests | store: lost via expiry and via hello carry `transient`; hub: a single eligible provider is reused for the second attempt after a lost first attempt; e2e `single_worker` then expects `passed` with attempts `[lost@local, passed@local]` |

### Recorded with M2 (behaviour made stricter; no observable contract changed)

| Item | Decision |
|---|---|
| Self-fence clock (§5.2) | The worker fences when **either** the monotonic or the wall-clock time since the send of its last successful sync reaches `lease_ttl_s`. Go's monotonic clock stops while a host sleeps or a VM is paused (darwin `mach_absolute_time`, Linux `CLOCK_MONOTONIC`), so monotonic alone let a woken worker run past the hub's expiry. A wall clock stepping forward only fences early (safe direction) |
| Fence during a graceful stop | `execjob.Spec.Fence` escalates a graceful cancel to an immediate kill, so "kills the job's tree immediately" holds even during the 10s grace |
| Unacknowledged leases | The worker lists once (as `starting`) any lease it cannot or will not run, so the hub stops re-sending it and it expires `lost`. Residual: the hub re-sends an unacknowledged lease indefinitely by design; liveness relies on the worker listing it |
| Sync answers | Only a decoded `200` moves the deadline; `503`, any other non-2xx, an undecodable body or a transport error is a failed sync (C1-7) |

### C2 fold-back: settled where DESIGN was silent (no observable contract changed)

| Area | Decision |
|---|---|
| contain | The journal hook is called twice (before launch; again once the process exists, before user code — still suspended on Windows) because a pid exists only after creation. `Wait` returns only when the tree is gone (it kills leftovers). `LeaderStart` is boot-scoped (Linux `boot_id` hash in its high bits; macOS compares with `kern.boottime`), so a journal entry from another boot is never swept; PGID ≤ 1 and the worker's own group are refused. Windows: `os/exec` with `CREATE_SUSPENDED\|CREATE_NEW_PROCESS_GROUP`, main thread found by a toolhelp thread walk and resumed after the Job Object assignment and the second journal call (A5, no cgo). Docker: `rm -f` by label until two listings 200ms apart are empty; the residual window of a create finishing later is a declared limit, removed by the next start's sweep |
| sysload | Linux `/proc/loadavg` ÷ CPUs and `MemAvailable`; macOS `vm.loadavg` ÷ `hw.ncpu` and free+speculative+purgeable+file-backed pages; Windows `GetSystemTimes` deltas and `GlobalMemoryStatusEx` (lazy kernel32); disk free to caller. CPU clamped to 0..1 |
| workspace | `clean` = `git clean -ffdx` (nested repositories removed too); `reuse` = `git clean -ffd` (ignored files survive, other untracked files do not); declared in-workspace caches spared by anchored patterns; a cache path of `.` or escaping with `..` fails the acquire; a broken worktree is rebuilt |
| execjob / exec | Env precedence base < `CI=true` < job `env` < secrets; container jobs may not set `PATH`, `HOME`, `USERPROFILE`, `DOCKER_*`. Timeout is one budget from the first process start, exit 124. A cancel writes no result file; `Spec.Fence` escalates to an immediate kill. `exec --plan` prints one JSON line `{key, restore_key, paths}` (the M3 stub contract freezes it). `exec` reads declared secrets from the process environment by name; a missing one exits 64 |
| client | `run --json` `attempts` is a count; a hub-side manifest error exits 64; 401/404 from the hub exit 64; calls retry up to 20s on transport errors and `503`; a `409 stale` on the bundle upload exits 79; `init --local` never overwrites and stores generated tokens in 0600 `file:` refs; `config.yaml` is optional for the client |
| workerd | A job that cannot run posts no result (the lease expires `lost`; with R6-1 it is retried, also on the same worker); a hub cancel posts `failed`, exit 143, `artifacts` absent (the hub maps it to `canceled`); shutdown posts no result; `accepting` returns below 0.9 × `max_cpu` and at 1.25 × the memory floor; a startup sweep that keeps failing exits non-zero with the journal kept |

Resolved after C2: `ciproxy worker` used to fail closed after ~8s when the `docker` CLI was installed but its daemon did not answer, even for native-only jobs. `contain.Sweep` now skips the container sweep when no container is journaled and the daemon does not answer (every container is journaled with its label before `docker run`, so none of ours can be running); with a journaled container it still fails closed (`TestSweep_DaemonDownWithoutJournaledContainerSucceeds`).

### Advisory size (W4) at or above +50% in M2

| Package | Lines / budget | Answer |
|---|---|---|
| contain | 724 / 350 | Three platforms plus Docker behind one API; the zombie-aware group check (a worker in a container without an init would otherwise hang in `Wait`); boot-scoped sweep safety |
| workerd | 1003 / 400 | Bundle fetch with the full-bundle retry, the log poster with rewind and `complete=1`, artifact upload, cancel/shutdown settlement, the journal, the dual-clock fence, the once-listing of unrun leases, the CA-aware HTTP client |
| cli | 1817 / 850 | Seven commands now live here (`hub`, `worker`, `run`, `exec`, `status`, `cancel`, `providers`, `init`); `run` alone carries submit, bundle upload with retry, the log loop across attempts, artifacts, `--json` and the exit-code mapping |
| sysload | 200 / 150 | Three OS sources; under the +50% line |

## 9. M3 design-change notes (R6)

### R6-2 (approved by the watchdog at `3abfca3`; implemented in U3.1): store API for remote refs and the commit-status outbox

| | |
|---|---|
| Contract touched | The store API (frozen at C1). The DDL does **not** change: `remote_refs`, `runs.remote_json` and `legs.status_reported` already exist in §2.3; `api.go` says "remote_refs transitions and the commit-status outbox arrive in M3" |
| Change (additive; each a named CAS transaction per I1, no IO inside) | `RecordRemote(runID, facts)` writes `runs.remote_json` (`reachable`, `tip`, `owned`, `push_block`) for an active run. `InsertRefIntent(runID, ref, sha, now)` creates the `intent` row before any push (guard: no row). `MarkRefPushed(runID)` intent → pushed. `MarkRefMoved(runID)` intent/pushed/deleting → moved. `BeginRefDelete(runID, now)` pushed → deleting only when the run is terminal **and** every attempt of the run is physically terminal **and** its artifacts are finalized (no passed or failed attempt with `artifacts_state` unset) (§5.4 Delete). `MarkRefDeleted(runID, now)` deleting → deleted. Reads: `RemoteRef(runID)`, `RemoteRefsIn(states…)` for the janitor (§5.4: owned rows only). Outbox: `PendingStatuses()` lists legs whose reported status differs from the state to report; `MarkStatusReported(legID, from, to)` CAS on the previous value (§7.2 commit status: posted after the transaction) |
| Why | §5.4 and §7.2 need durable intent-before-push, guarded deletion (I7) and an at-least-once status outbox; none of it can be expressed with the M1 API |
| Tests | One test per transition and guard, in `internal/store`, as for §4.1; `DeleteExpiredRuns` already respects `remote_refs` states |

## 10. v0.2 design-change notes (R6)

### R6-3 (approved by the owner 2026-11-23, with `require_title: true` on their hub): run registry — every run says what it is and who launched it

| | |
|---|---|
| Contract touched | DTO `POST /v1/runs`; the run DTO in `GET /v1/runs/{id}` and `GET /v1/status`; the `runs` table (schema version 2); `ciproxy run` flags and two environment variables; one hub config key; `ciproxy status` output. All additive: a v0.1 client still submits to a `require_title: false` hub |
| Change | **Client.** `ciproxy run` takes `--title TEXT` (one line, at most 120 bytes) and `--description TEXT` (at most 2000 bytes, newlines allowed); `CIPROXY_RUN_TITLE` and `CIPROXY_RUN_DESCRIPTION` supply them when the flags are absent, so an agent can set them once per session. **Wire.** The submission gains `title` and `description`; the hub adds `client`, the `name` of the `clients[]` entry whose token submitted the run, so attribution cannot be forged by the caller. **Hub.** `hub.require_title` (default `false`): when `true` a submission without a title is refused `400 invalid` and `run` exits `64` naming `--title`. Both texts pass through the hub's redactor (its own tokens and every configured secret) before they are stored, and are refused if they carry control characters other than `\n` in the description. **Store.** `runs` gains `title TEXT NOT NULL DEFAULT ''`, `description TEXT NOT NULL DEFAULT ''`, `client TEXT NOT NULL DEFAULT ''`; `migrate` moves a version-1 database to version 2 with three `ALTER TABLE … ADD COLUMN` in one transaction (still no framework, W-M1), and a fresh database gets version 2 directly. **Read side.** Every run DTO carries the three fields; `ciproxy status` shows the title (truncated) next to each active run and its legs' providers; `--json` carries all three |
| Not changed | The job hash, the result cache, supersede and dedupe ignore title and description (a retitled run of the same commit is still a cached green); `submission_id` idempotency keeps the first submission's texts; no per-user authorization (DESIGN §6.1: every client is an administrator) |
| Why | The owner runs many agent sessions against one hub and needs to see, from the hub and from a phone, what each running job is for and which session started it; today a run carries only project, branch, commit and target |
| Tests | `internal/store`: migration 1→2 keeps every row and adds empty texts; `SubmitRun` stores the texts and the client. `internal/hub`: `require_title` refusal, client attribution from the token, a secret in a title is stored as `***`, control characters refused. `internal/cli`: flags beat the environment, `status` shows the title. One `test/e2e` case submits with a title and reads it back from `GET /v1/status` |

### R6-4 (approved by the owner 2026-11-25, v0.2 Tier 1): `PowerController` — wake cloud workers on demand and stop/deallocate them when idle

| | |
|---|---|
| Contract touched | Hub `config.yaml` (`providers[].power` on `type: worker`); `internal/power` (`Controller` interface + `oci`, `azure`, `command` drivers); `internal/router` (`Candidate.Wakeable`, `NeedsWake`, `WakePenalty`, and `Action` `Wake`); `GET /v1/status` (`ProviderStatus.Power`); `POST /v1/providers/{id}/power` (`wake` \| `sleep` \| `status`); `ciproxy providers --wake ID` / `--sleep ID`. All additive: existing v0.1 configs, wire clients, and the `Provider` interface do not change |
| Change | **Config.** A `worker` provider may declare a `power:` block (`driver: oci \| azure \| command`, `idle_timeout` default `15m`, `wake_timeout` default `3m`, `wake_penalty` default `0`, optional static `platforms`/`docker`/`tags` before first sync, plus driver fields). **Router.** A stale worker with `power` configured remains eligible with `NeedsWake: true` and effective priority `Priority - WakePenalty`. When selected, `Rank` returns `Action: Wake` instead of `Claim`. **Hub.** Power operations (`Wake`, `Sleep`, `State`) run on dedicated goroutines off the scheduler (I2, W5). A worker is never claimed while `stopping`; a wake requested during `stopping` queues `wakePending` and runs as soon as `Sleep` finishes. After `idle_timeout` with zero live attempts and no queued leg selecting it, the hub calls `Sleep` (`SOFTSTOP` on OCI, `deallocate` on Azure) to stop compute billing while preserving the boot volume and warm caches. If the worker fails to sync within `wake_timeout`, the hub records a transient provider failure/cooldown so legs can fall back to other providers. **API & CLI.** `POST /v1/providers/{id}/power` allows manual `wake`/`sleep`/`status`; `ProviderStatus.Power` exposes driver, state, idle/wake timestamps, and scrubbed last error; `ciproxy providers --wake ID` and `--sleep ID` expose manual control |
| Not changed | The `Provider` interface, SQLite schema (power state is ephemeral runtime state recovered via `State()` on startup and worker syncs), direct dependency allowlist (W1: `oci` and `az` are invoked via `internal/contain`, no cloud SDKs) |
| Why | Paid cloud workers (such as OCI A1 Flex or Azure VMs) burn compute credit 24/7 while idle; stopping/deallocating on idle and waking on demand cuts idle spend while preserving warm build caches |
| Tests | `internal/config`: validation & defaults for `oci`, `azure`, `command` power blocks and refusal on hosted providers. `internal/power`: real CLI invocation tests via fake scripts in `t.TempDir()` verifying exact argv, state parsing, and timeout containment for `oci`, `azure`, and `command`. `internal/router`: sleeping worker eligibility, `wake_penalty` ordering vs awake workers, waking when higher-priority awake workers are busy. `internal/hub`: demand-driven wake → worker sync → claim, `idle_timeout` auto-sleep, `wake_timeout` cooldown fallback, wake-during-sleep race guard, manual `/v1/providers/{id}/power` API. `internal/cli`: `--wake`, `--sleep`, and power status rendering |

### R6-5 (approved by the owner 2026-11-25, primary/standby hub failover): `backup_hub` client/worker failover and `GET /v1/snapshot` hot SQLite replication

| | |
|---|---|
| Contract touched | Hub `config.yaml` (`client.backup_hub`, `worker.backup_hub`, env `CIPROXY_BACKUP_HUB_URL`); `store.DB.Snapshot`; hub route `GET /v1/snapshot` (client bearer auth). All additive: single-hub configs and v0.1 clients/workers continue unchanged |
| Change | **Config.** `client.backup_hub` (and `CIPROXY_BACKUP_HUB_URL`) and `worker.backup_hub` declare an optional standby hub URL for active/standby setups where only one hub runs at a time. **Client & worker failover.** When the active hub is unreachable or returns `503 unavailable`, CLI clients and `ciproxy worker` automatically switch to the other hub URL; a worker whose old session epoch is unknown to the promoted standby receives `409 stale`, fences any old jobs, and starts a clean session (`I6` intact). **Snapshot.** `store.DB.Snapshot(ctx, dstPath)` runs SQLite `VACUUM INTO` on the writer connection to produce a transactionally consistent single-file backup (no WAL dependency), served by `GET /v1/snapshot` behind client bearer auth so a standby controller can replicate `ciproxy.db` cleanly |
| Not changed | Single-hub invariant (`B1`, `I1`–`I8`): only one hub runs at a time; external failover orchestration decides leader/standby. No new `go.mod` dependencies (`W1`) |
| Why | Enables a primary Mac hub with an Always-Free cloud standby hub: zero-touch failover if the primary goes offline and quiet-moment handback when it returns |
| Tests | `internal/config`: validation of `backup_hub` URLs and duplicate refusal. `internal/store`: `Snapshot` produces an independent valid SQLite DB matching live rows. `internal/hub`: `GET /v1/snapshot` requires auth and streams a readable SQLite snapshot. `internal/cli` and `internal/workerd`: automatic failover from unreachable primary to `backup_hub` and back |

### R6-6 (approved by the owner 2026-11-26, v0.2 Tier 2 Phase 1): Worker janitor, storage budget caps, and disk-pressure gate

| | |
|---|---|
| Contract touched | Worker `config.yaml` (`worker.max_work_gb`, `worker.min_free_disk_gb`, `worker.ws_ttl`, `worker.docker_max_gb`); `wire.WorkerLoad.Reason`; `internal/workspace` (`Release` post-job trim and `Store.Sweep`); `internal/contain` (`DockerDiskUsage`, `DockerPrune`); `internal/workerd` (janitor loop and disk-pressure hysteresis); `internal/cli` (`status` / `providers` rendering of `NOT accepting (disk low)`). All additive: omitting the new worker fields keeps v0.1 behavior unchanged |
| Change | **Config.** `worker.max_work_gb` (GiB cap on `work/ws` + `work/cache`), `worker.min_free_disk_gb` (free-disk floor on the `work_dir` volume), `worker.ws_ttl` (max idle age for worktrees), and `worker.docker_max_gb` (GiB cap on Docker images and build cache) are all optional (0 = disabled, negative refused). **Post-job trim.** For `workspace: clean` jobs, `Workspace.Release()` immediately runs `git clean -ffdx` (sparing declared in-workspace `cache:` paths) before freeing the slot so gigabytes of untracked build artifacts do not sit idle between runs. **LRU eviction.** `workspace.Store` records last-used timestamps per worktree (`ws/<project>/<job>/.used-<n>`) and per cache key (`cache/<project>/.used-<key>`). On post-job and hourly sweeps (serialized off the sync loop), `Sweep` never touches busy worktrees or active cache keys; it evicts expired worktrees (`ws_ttl`), then oldest non-busy worktrees (burst slots `n > 0` before primary `n == 0`), then oldest unused cache directories, and when Docker is available `workerd` prunes unused Docker build cache / images to honor `docker_max_gb` and `min_free_disk_gb`. **Disk-pressure gate.** If volume free space remains below `min_free_disk_gb` after sweeping, `workerd` reports `Accepting: false` with `Reason: "disk low"` and returns to accepting only at `1.25 × min_free_disk_gb` (matching `min_free_mem_mb` hysteresis); `ciproxy status` and `ciproxy providers` display `NOT accepting (disk low)` |
| Not changed | `workspace: reuse` semantics (ignored files remain untouched on `Release`); direct dependency allowlist (`W1`). (`workers` gains additive columns `docker_only` and `reject_reason` via schema migration 2→3) |
| Why | Unbounded build outputs, burst worktrees, caches, and Docker layers fill worker disks on small cloud VMs and crash unrelated services |
| Tests | `internal/config`: validation of all four storage cap keys. `internal/workspace`: post-job trim on `clean` (sparing caches) vs no trim on `reuse`, TTL expiry, burst-before-primary LRU worktree eviction, busy-slot safety, cache eviction. `internal/contain`: fake `docker` script tests for `DockerDiskUsage` and `DockerPrune`. `internal/workerd`: post-job + periodic sweep trigger, disk-pressure gate hysteresis (`NOT accepting (disk low)`), recovery at `1.25×` floor |

### R6-7 (approved by the owner 2026-11-26, v0.2 Tier 2 Phase 1): Option 2 container mode (`container.dockerfile`, `container.fallback: native`, `worker.docker_only`, UID/GID ownership)

| | |
|---|---|
| Contract touched | `.ciproxy.yaml` (`jobs.<name>.container.dockerfile`, `jobs.<name>.container.fallback`); `config.yaml` (`worker.docker_only`, `providers[].power.docker_only`); `wire.WorkerCaps.DockerOnly`; `router.Leg.HasContainer` and `router.Candidate.DockerOnly`; `contain.EnsureImage` and `contain.dockerRun` (`--user uid:gid`, writable `HOME`); `execjob.Spec.NoDocker`. All additive: existing `container: {image: ...}` manifests without `fallback` retain `requires.docker = true` and identical canonical job hashes |
| Change | **Manifest.** `container.dockerfile` (clean relative path inside the repo) is mutually exclusive with `container.image`; exactly one must be set when `container:` is present. `container.fallback` accepts `"native"` (optional; default empty = strict). When `fallback` is unset, `Expand` still sets `requires.docker = true` (v0.1/C1 behavior); when `fallback: native`, `requires.docker` is NOT forced, so workers with `docker: true` run the job in the container while workers with `docker: false` run it natively. **Dockerfile image caching.** `contain.EnsureImage` hashes the Dockerfile contents (sha256 prefix), tags `ciproxy-img/<project>:<hash16>`, inspects locally first, and runs `docker build` once on a miss (singleflight per tag, streaming build output to the job log). **Container ownership.** On Unix, `contain.dockerRun` passes `--user <uid>:<gid>` and `-e HOME=/tmp` so files created in `/work` and mounted cache directories are owned by the worker UID/GID rather than root, preventing `permission denied` on host `git clean` and LRU eviction. **Docker-only workers.** `worker.docker_only: true` (and static `providers[].power.docker_only: true`) is advertised in `wire.WorkerCaps.DockerOnly`; `router` only dispatches jobs with `container != nil` to `docker_only` workers and refuses them when `docker: false` |
| Not changed | Existing `container: {image: ...}` canonical JSON and `JobHash` (`dockerfile` and `fallback` use `omitempty`); `Provider` interface; direct dependency allowlist (`W1`) |
| Why | Lets repositories adopt reproducible Dockerfile-built environments gradually (falling back to existing native workers) while allowing bare Docker-only cloud VPSes to run only containerized jobs cleanly without root-owned workspace pollution |
| Tests | `internal/manifest`: `dockerfile` vs `image` mutual exclusion, path-escape refusal, `fallback: native` leaves `requires.docker` false while default keeps it true, canonical hash preservation. `internal/config`: `worker.docker_only` and `power.docker_only` parsing/validation. `internal/contain`: `--user uid:gid` and `-e HOME=/tmp` argv check, fake `docker` tests for `EnsureImage` cache hit/miss and path validation. `internal/execjob`: `container.dockerfile` build + run and `fallback: native` with `NoDocker: true`. `internal/router` and `internal/hub`: `docker_only` rejects native jobs, accepts container jobs, and `fallback: native` routes to both Docker and non-Docker workers |

### R6-8 (approved by the owner 2026-11-26, v0.2 Tier 2 Phase 2): Live provider admin API, worker binary endpoint, and Hetzner + ephemeral OCI/Hetzner power drivers

| | |
|---|---|
| Contract touched | SQLite schema v4 (`dynamic_providers` table); hub routes `POST /v1/providers`, `DELETE /v1/providers/{id}`, `GET /v1/worker-binary/{os}/{arch}`; `wire.CreateProviderRequest`, `wire.CreateProviderResponse`, `wire.ProviderStatus.Dynamic`, `wire.PowerStatus.Mode`; `config.Power` (`driver: hetzner`, `mode: stop \| ephemeral`, `max_uptime`, ephemeral cloud-init fields, JSON marshaling on `Power` and `Duration`); `internal/power` (`hetzner` stdlib `net/http` driver + `mode: ephemeral` on `oci` and `hetzner`); `internal/provider/worker` (dynamic token registration/revocation); `internal/cli` (`providers --remove ID`). All additive: existing static configs and `mode: stop` drivers remain unchanged |
| Change | **Live Provider Admin API.** `POST /v1/providers` (client bearer auth) validates and registers a dynamic worker provider in SQLite (`dynamic_providers`: `id`, `trust`, `priority`, `token_hash`, `power_json`, `created_at`), generates a random one-time worker bearer token (`cpw_…`, returned once in the response; only its SHA-256 hash is stored in SQLite; for ephemeral power workers the hub writes a `0600` token file under `<home>/secrets/` referenced via `file:` so raw secrets never enter SQLite), registers the token and adapter live without restarting the hub or disrupting active runs, and starts power reconciliation if configured. `DELETE /v1/providers/{id}` refuses static providers (`400`) and providers with live attempts (`409 stale`), triggers cleanup sleep for active ephemeral VMs, removes the provider live, and revokes its token. Standby hubs inherit all dynamic providers automatically via `GET /v1/snapshot` (`R6-5`; persistent dynamic workers work from `token_hash` alone, while dynamic ephemeral workers also require syncing `<home>/secrets/`). **Worker binary endpoint.** `GET /v1/worker-binary/{os}/{arch}` (authenticated by client or worker bearer token, strict OS/arch allowlist) serves staged `<home>/binaries/ciproxy-<os>-<arch>` (falling back to the running hub binary when matching host OS/arch) so cloud-init on a fresh tailnet VPS can fetch the exact matching `ciproxy` binary. **Hetzner + Ephemeral power drivers.** `driver: hetzner` calls Hetzner Cloud REST API (`https://api.hetzner.cloud/v1/servers`) using Go stdlib `net/http` (`W1`: zero new `go.mod` deps). Both `oci` and `hetzner` support `mode: stop` (default; note Hetzner still bills stopped VMs) and `mode: ephemeral`: `Wake` is idempotent by label/tag (`ciproxy-worker=<id>`) and creates a fresh VM with minimal `cloud-init` (Tailscale join with secret-ref auth key, Docker + `ciproxy` install, `docker_only: true`, disk caps, and OCI metadata `169.254.169.254` iptables block for `ciproxy-worker`); `Sleep` terminates/deletes all matching VMs by label/tag; `State` queries by label/tag so hub restarts/failover never leak VMs. Hub enforces `max_uptime` (default `2h` for ephemeral) by draining and sleeping any ephemeral VM past its cap |
| Not changed | Static `config.yaml` providers; `Provider` interface; `mode: stop` behavior on `oci`/`azure`/`command`; direct dependency allowlist (`W1`); non-blocking scheduler (`W5`); secret hygiene (`I8`) |
| Why | Enables zero-restart onboarding of persistent VPS workers and zero-idle-cost ephemeral cloud burst workers (OCI & Hetzner) that survive hub failover automatically |
| Tests | `internal/store`: migration v3→v4, `CreateDynamicProvider`, `DeleteDynamicProvider` (refused with live attempts), `ListDynamicProviders`. `internal/config`: validation and JSON round-trip for `hetzner`, `mode: ephemeral`, `max_uptime`. `internal/power`: `httptest` fake Hetzner Cloud API (`stop` and `ephemeral`, idempotent `Wake`, label-based `State`/`Sleep`), fake `oci` script ephemeral tests (`launch`/`list`/`terminate`, temp user-data cleanup, OCI metadata iptables block in cloud-init). `internal/hub` & `internal/provider/worker`: live `POST /v1/providers` → worker sync & run → `DELETE /v1/providers/{id}`, `409` on live attempt, restart reload from SQLite, `GET /v1/worker-binary/{os}/{arch}`, `max_uptime` drain & sleep |

### R6-9 (approved by the owner 2026-11-30): a worker's Docker daemon platform — Linux container jobs on a Windows or macOS worker

| | |
|---|---|
| Contract touched | SQLite schema v6 (`workers.container_platform`); `wire.WorkerCaps.ContainerPlatform` (`container_platform`); `wire.Assignment.Platform` (`platform`); `wire.ProviderStatus.Platforms` lists the daemon platform after the host's; `router.PlatformOffer.ContainerOnly`; `contain.DockerServerPlatform`. All additive (`omitempty`, column default `''`): a worker or hub without the change ignores the field |
| Change | **Worker.** The Docker probe (once a minute) now reads the daemon's `{{.Server.Os}}/{{.Server.Arch}}`. When the daemon answers and its platform is not the host's — Docker Desktop's Linux engine on Windows, Colima or Docker Desktop on macOS — the worker reports it as `caps.container_platform`. **Hub and router.** A worker with `container_platform` gets a second platform offer marked `ContainerOnly`: only a leg with a `container:` block may take it (a `fallback: native` leg included), and only while the worker reports Docker. A leg with no `requires.os`/`arch` still takes the host offer first (list order); native legs never see the container offer. **Assignment.** The hub sends the chosen platform. A worker given a platform that is not its host's runs the job in its container or not at all: without a `container:` block or without Docker it refuses before any checkout, writes why to the job log and posts no result, so the lease ends `lost` and `retry: infra` applies. Cache keys render `{{os}}`/`{{arch}}` as the assigned platform. **Display.** `ciproxy providers` shows `worker windows/amd64 +linux/amd64 (docker)` |
| Not changed | Manifest and config schemas (no new key: the capability is detected); `Provider` interface; trust and priority (a worker keeps one of each, whichever platform it runs a job on); native job routing; direct dependency allowlist (`W1`) |
| Why | `requires: {os: linux, arch: amd64}` container jobs (Android builds, whose SDK tools ship for x86-64 Linux only) had one eligible worker in the owner's fleet; a Windows workstation already running Docker Desktop's Linux engine could not take them because a worker advertised only its host platform |
| Upgrade order | The schema moves to v6, which an older hub refuses to open: upgrade the standby hub with the primary, before a snapshot of the v6 database reaches it. Workers may be upgraded in any order; an old worker simply reports no `container_platform` |
| Tests | `internal/router`: container-only offer taken by strict and `fallback: native` container legs, never by native legs or while Docker is down, host offer kept for platform-free legs. `internal/hub`: a `windows/amd64` worker with a `linux/amd64` daemon runs a `linux/amd64` container leg as `linux/amd64` and shows both platforms in status; a native `linux/amd64` leg stays queued. `internal/store`: migration v5→v6 keeps worker rows, matches a fresh schema, persists and clears the field on sync and hello. `internal/provider/worker`: the assignment carries the claimed platform. `internal/workerd`: `containerPlatform` rules; a foreign-platform assignment without a container never checks out or runs and logs the refusal. `internal/cli`: the providers line shows both platforms |

### R6-10 (approved by the owner 2026-11-30): container caches in Docker volumes on Windows workers

| | |
|---|---|
| Contract touched | Container-mode cache mounts on a Windows worker (`runtime.GOOS == "windows"`): `contain.Mount.Host` may be a Docker volume name; `contain.CacheVolumePrefix`, `contain.CacheVolumeSizes`, `contain.RemoveCacheVolumes`; `workspace.CacheVolumes` and `Store.UseCacheVolumes`; `Store.Sweep` sizes and removes cache volumes. Internal only: no manifest, config, wire or schema change |
| Change | **Mounts.** On a Windows worker each container cache path is a Docker named volume `ciproxy-cache-<16 hex of sha256(project/safeKey)>-<8 hex of sha256(safePath)>` instead of a bind mount of `work/cache/<project>/<safeKey>/<safePath>`; Docker creates it on the first `-v name:/target`. All volumes of one key share the prefix `ciproxy-cache-<keyhash>-`. **Bookkeeping.** `CacheMounts` still creates `work/cache/<project>/<safeKey>` and stamps `.used-<safeKey>`; the key is held exclusively as in PR #13, and LRU order comes from the stamps. **Janitor.** One `docker system df -v` snapshot per sweep; `UsedBytes` (checked against `max_work_gb`) includes the volumes of every listed or held key; evicting a key removes its volumes after its directory is moved to trash, and their bytes count as reclaimed; volumes whose key has no directory and no holder (a failed removal, a wiped work directory) are removed on every sweep. A key a running job holds is never touched, and a job that needs a key whose volumes are being removed waits until they are gone. A failed snapshot is reported and leaves the volumes alone for that sweep; directory eviction goes on |
| Not changed | Native jobs; Linux and macOS workers (bind mounts as before); manifest and config schemas; wire; `Provider` interface; direct dependency allowlist (`W1`). `internal/workspace` runs no docker command: it uses only the `CacheVolumes` hook |
| Why | Docker Desktop's engine on Windows is a Linux VM, and an NTFS folder bind-mounted into it is slow for small files: measured 100 s vs 0.56 s for 20k files (~180×) against a named volume, and ~10× for a small `cargo build`. A real Android job timed out at 45 min in setup. Docker Desktop's virtual disk may not shrink when files are deleted, so Windows workers should set `max_work_gb` |
| Tests | `internal/contain`: `parseVolumeSizes` on a realistic `docker system df -v` (sections before and after the volume table, the blank line ending it, CRLF, an empty table, a missing table and an unreadable size refused); fake `docker` script for `CacheVolumeSizes` and `RemoveCacheVolumes`; a non-cache volume name refused before any call. `internal/workspace` (fake `CacheVolumes`): deterministic volume names per key and path, key directory and stamp still made, exclusive key wait; `Sweep` counts volume bytes against `MaxWorkBytes`, evicts the oldest key with exactly its volumes, keeps a held key's volumes, removes orphans, keeps evicting directories when sizing fails and removes the leftovers as orphans once it works; `CacheMounts` waits while a key's volumes are being removed. Existing bind-mount tests unchanged |

### R6-11 (approved by the owner): embedded management dashboard

| | |
|---|---|
| Contract touched | Hub HTTP routes `GET /ui`, `GET /ui/` and the dashboard's static assets under `/ui/`. The hub origin now also serves the operator's browser client (§8.2) |
| Change | **Routes.** `GET /ui` redirects to `/ui/`. The hub embeds public HTML, CSS and JavaScript with no API data. The UI reads the existing client API for status, runs, byte-offset log polls and artifacts, and uses the existing cancel, disabled, probe and power actions. **Trust and authentication.** The browser runs at the hub origin and the operator signs in with a full-control client bearer token. The UI keeps the token in session storage, sends it only in the same-origin Authorization header and clears it on sign-out or rejection. No cookies or server-side login session. **Response headers.** The UI sets a CSP allowing same-origin resources, disallowing inline scripts and styles, base URLs, form submission and framing, plus `X-Content-Type-Options: nosniff` and `Referrer-Policy: no-referrer`. API values are rendered as text |
| Not changed | Existing API routes, token permissions, worker access, manifest and config schemas, SQLite schema, scheduler ownership, Go module allowlist and Go-only build |
| Why | Give an operator the hub and provider status, run output and common controls in a browser on desktop or phone. Lift the dashboard non-goal in §9 |
| Tests | Real hub with an injected clock and file-backed SQLite verifies unauthenticated static serving and redirect, security headers, asset loading and existing client authentication. A throwaway quickstart hub and worker verify the operator views in headless Chrome |
