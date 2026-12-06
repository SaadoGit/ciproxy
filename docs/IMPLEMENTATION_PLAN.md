# ciproxy v0.1 — Implementation Plan (final)

Companion to `DESIGN.md` (`§` and invariants `I1`–`I8` point there). Decisions behind it: `reconciliation.md`.
Executor: one **orchestrator** (Opus 5.5, high) running work units in parallel sessions. One **watchdog** (Neon, high) guarding against drift.
Pinned so M0 never waits: module `github.com/SaadoGit/ciproxy`, license Apache-2.0, YAML `go.yaml.in/yaml/v3`, `go 1.26` (D6).

## 0. Roles

| Role | Does | Does not |
|---|---|---|
| Orchestrator | Splits waves, briefs units with their owned paths and named tests, applies shared-file wiring, merges, runs the gate once per milestone, writes R6 notes | Implement a unit's package itself, or merge a unit whose named tests were not shown running |
| Unit session | Builds its owned paths, runs its named commands, reports real output | Edit a path it does not own, run the full gate, start subagents |
| Watchdog | Reads each unit's diff before merge against W1–W7, spot-runs the named tests, audits invariants at checkpoints | Request features, block on style, re-run the gate, stop a unit on a line count |

## 1. Rules for every milestone

| # | Rule |
|---|---|
| R1 | Contracts first, proof before freeze. Each milestone opens with a serial contract unit. Contracts written in U1.0 are **provisional** and freeze at C1, after the slice proof (U1.10) has passed on them. |
| R2 | A unit edits only the paths it owns. Shared files belong to the orchestrator in every milestone: `go.mod`, `internal/provider/registry.go`, the route table in `internal/hub/api.go`, `cmd/ciproxy/main.go`, `Makefile`, and `.github/workflows/ci.yml` once U0.3 has merged. A unit requests its one-line wiring. A unit adding a file to a package owned by an earlier unit touches only that new file. |
| R3 | A unit is done when its named tests exist, pass, and the session reports the real output. |
| R4 | Two lanes, each run once. `make check` (fast lane) by units as they go. `make gate` (`check` plus `go test -tags e2e ./test/e2e ./test/security`) once per milestone, on the integrated head, by the orchestrator. |
| R5 | Evidence is labeled: **executed** (ran on that OS/arch), **cross-built** (compiled only), **skipped** (with the logged reason), **not run**. A skip or a cross-build is never reported as a pass. |
| R6 | A change to an observable contract or a trust boundary is a written design-change note, approved before the code. Observable contract: tables and states, DTOs, routes, commands and flags, config and manifest keys, exit codes, the `Provider` interface. Everything else is the unit's judgment. |
| R7 | Tests prove behaviour: real git in `t.TempDir()`, real SQLite files, `httptest` fakes for vendors, injected clock. No test sleeps longer than 2s. No live network in CI. A test double of `store` is a breach: the store is the thing under test. |

## 2. Watchdog rules

A breach marked **stop** halts the unit and goes to the orchestrator. A rule marked **ask** produces one question; the unit continues unless the answer reveals a stop.

| # | Rule | Evidence | Action |
|---|---|---|---|
| W1 | Direct dependencies are the four of DESIGN §1. Indirect ones are read, not forbidden. | `go list -m -f '{{if not .Indirect}}{{.Path}}{{end}}' all` | stop |
| W2 | Nothing from DESIGN §9 is built, however small or "almost free". This includes the `external` runner and `PowerController`. | diff | stop |
| W3 | No observable-contract change without R6. Private helpers, file names and internal structure are not contract. | diff of `schema.sql`, `wire/`, `provider/provider.go`, route table, flag sets, `config`, `manifest/types.go`, `stubs/contract.go` | stop |
| W4 | Size is a smell, not a gate. Advisory budgets, counted as non-blank, non-comment lines of non-test Go by `scripts/loc.sh`: manifest 450, config 300, store 650, fsstore 250, router 220, quota 200, provider core 300, mock 200, provider/worker 400, hub 1300, wire 300, gitx 550, scrub 150, execjob 450, contain 350, workspace 250, workerd 400, sysload 150, secretscan 150, cli 850, githubactions 400, xcodecloud 350, codemagic 250, ghstatus 100, stubs 150. Total ≈ 9,100. | `scripts/loc.sh` | ask at +50%: "what is this package doing that the design did not expect?" |
| W5 | State has one owner (I1, I2, the owner table of DESIGN §1). The scheduler goroutine never blocks on network, git or provider IO. Adapters start no goroutines and keep no job state outside `Handle.Data`. `router` and `quota` do no IO and read no clock. No IO between `BEGIN` and `COMMIT`. | `TestHub_SchedulerNeverBlocksOnSlowDispatch`; imports of `router` and `quota`; reading every `store` transition | stop |
| W6 | No project-defined interface with a single implementation, except `Provider` and a test `Clock`. Standard-library interfaces are fine. No framework layers (plugin loaders, event buses, DI containers, middleware stacks). | diff | ask; stop if the answer is "for later" |
| W7 | Zero personal data: no real hostnames, user names, home paths, private repositories, overlay-network names or credentials in code, tests, fixtures or docs. Use `example-org`, `example-app`, `mac-1`, `hub.example.internal`. | `scripts/check-hygiene.sh`, plus reading new fixtures | stop |

Drift signals worth a question even when no rule is broken: a retry loop wrapped around a transition instead of a guard inside it; a test that asserts a struct's shape instead of an outcome; a `TODO` naming a non-goal; an adapter that needs a hub special case; a second code path that recovers output by running the job again (I5).

Highest-risk units, which get the strongest session and an independent review before merge: **U1.3, U1.8, U1.9, U2.3a, U3.1**.

## M0 — Scaffold and CI

Goal: an empty but honest repository that builds everywhere and gates itself.

| Unit | Owns | Deliverable |
|---|---|---|
| U0.1 scaffold (serial) | `go.mod`, `cmd/ciproxy/`, `Makefile`, `.gitignore`, `LICENSE`, `README.md`, `ciproxy.example.yaml` | Subcommand switch for the eight commands of DESIGN §1 (each prints `not implemented`, exit 64), `ciproxy version`, example config copied from §2.2 |
| U0.2 sqlite proof | `internal/store/open.go`, `open_test.go` | Opens a file DB with the DSN pragmas of §2.3, round-trips a row, asserts the pragmas on a second connection |
| U0.3 CI and hygiene | `.github/workflows/ci.yml`, `scripts/check-hygiene.sh`, `scripts/loc.sh` | Native jobs on `linux/amd64`, `linux/arm64`, `macos/arm64`, `windows/amd64`; `darwin/amd64` cross-built. Hygiene script catches home paths, non-`example` emails, token prefixes, RFC 1918 and `100.64.0.0/10` addresses; allows loopback and RFC 5737 documentation ranges |

```sh
gofmt -l . | (! grep .)
for os in linux darwin windows; do CGO_ENABLED=0 GOOS=$os go vet ./... || exit 1; done
go test ./... -count=1
for t in darwin/arm64 darwin/amd64 linux/amd64 linux/arm64 windows/amd64; do
  export GOOS=${t%/*} GOARCH=${t#*/} CGO_ENABLED=0
  go build -trimpath -o /dev/null ./cmd/ciproxy && go test -c -o /dev/null ./internal/store || exit 1; done
scripts/check-hygiene.sh && go run ./cmd/ciproxy version
```

`make check` wraps exactly these. `go test -c ./internal/store` is what proves the CGO-free driver links on every target; building the CLI stub alone would not reference it.
Acceptance: all of the above locally; store test **executed** on four native targets and **cross-built** on the fifth.
**W-M0:** no cobra or viper; no release tooling; no lint suite beyond `gofmt` and `go vet`; no logic in the subcommand stubs.

## M1 — The whole hub, proven by a vertical slice

Goal: the control plane is complete and survives its crash windows, proven against a scripted provider and a protocol-level fake worker, before any contract freezes.

| Unit | Owns | Deliverable | After |
|---|---|---|---|
| U1.0 contracts, provisional (serial) | `internal/provider/{provider,errors}.go`, `internal/wire/`, `internal/manifest/types.go`, `internal/store/{schema.sql,api.go}` | Types, DDL and transition signatures as §2.3, §3, §4.1; compile-only | M0 |
| U1.1 manifest | `internal/manifest/` | Strict parse, validation, target closure, cycles, globs, effective job, canonical hash | U1.0 |
| U1.2 config | `internal/config/` | Load, secret refs, validation of §2.2 | U1.0 |
| U1.3 store | `internal/store/` | Migrations and every transition of §4.1 with its guard | U1.0 |
| U1.4 router and quota | `internal/router/`, `internal/quota/` | `Rank` per §4.3; period math and admission per §4.4 | U1.0 |
| U1.5 gitx | `internal/gitx/{treehash,bundle,snapshot,show}.go` | Scoped tree hash, bundle create/verify/fetch/pin, snapshot per §5.3 | U1.0 |
| U1.6 scrub and fsstore | `internal/scrub/`, `internal/fsstore/` | Redactor with resumable cut points; log files with two cursors; artifacts under `os.Root`; safe unzip | U1.0 |
| U1.7 mock and conformance | `internal/provider/mock/`, `internal/provider/providertest/` | Scriptable provider (results, delays on the injected clock, dropped replies); the suite every adapter must pass | U1.0 |
| U1.8 hub core | `internal/hub/`, `internal/cli/hub.go` | Scheduler, attempt runner (§3.1–3.3), source intake, supersede, client routes, startup seeding and probe, janitor | U1.1–U1.7 |
| U1.9 worker protocol, hub side | `internal/provider/worker/` | Sessions, held sync, lease routes, log intake, artifact upload (§5.2) | U1.3, U1.6 |
| U1.10 slice proof (serial) | `test/slice/` | A fake worker speaking `wire` over real HTTP (about 120 lines) and the recovery tests below | U1.8, U1.9 |

Acceptance. Every name is a test that must exist and pass.

| Area | Tests |
|---|---|
| manifest, config | `TestParse_Golden`, `TestParse_RejectsUnknownField`, `TestExpand_GroupWithAfterClosure`, `TestExpand_CycleIsError`, `TestJobHash_StableAcrossKeyOrder`, `TestJobHash_IncludesMergedDefaults`, `TestValidate_RetryNeverForcesDedupeOff`, `TestConfig_HostedTrustCapped`, `TestConfig_NonLoopbackNeedsTLS`, `TestConfig_ShortSecretRefused`, `TestConfig_ExternalTypeReserved` |
| store (I1, I3) | `TestStore_ClaimIsExclusive`, `TestStore_OneLiveAttemptPerLeg`, `TestStore_FinalizeRacesCancel_BillsOnceNoCache` (checked after reopening the file), `TestStore_FinalizeIsIdempotent`, `TestStore_StaleGuardChangesNothing`, `TestStore_SubmissionIDReplayReturnsOriginal`, `TestStore_PragmasOnEveryConnection` |
| router | `TestRank_FiltersCapabilityTrustHealthQuota`, `TestRank_PlatformChosenInsideQuota`, `TestRank_WeightBreaksPriorityTies`, `TestRank_StickyHomeIsStable`, `TestRank_SpillsWhenHomeBusy_ReturnsWhenFree`, `TestRank_MeteredSpillWaitsSpillAfter`, `TestRank_SpillClockRestartsOnRequeue`, `TestRank_OverThresholdSortsLast`, `TestRank_SecretRaisesMinTrust`, `TestRank_Deterministic` |
| quota | `TestPeriod_RolloverOnResetDay`, `TestLedger_AdmissionInequality`, `TestLedger_OverageRecorded`, `TestLedger_ReservationReleasedInItsOwnPeriod` (dispatch before reset, cancel after), `TestLedger_RepeatedTerminalPollBillsOnce`, `TestBilled_CeilTimesWeight` |
| gitx | `TestTreeHash_DocsOnlyCommitUnchangedUnderPaths`, `TestBundle_IncrementalSmallerThanFull`, `TestBundle_RoundTripUnpushedCommit`, `TestBundle_LeavesNoRefBehind`, `TestBundle_WrongSHARejected`, `TestBundle_MissingPrereqFallsBackToFullOnce`, `TestSnapshot_LeavesBranchAndIndexUntouched`, `TestSnapshot_StagedThenUnstagedUsesWorkingTree`, `TestSnapshot_TrackedFileMatchingIgnoreIncluded`, `TestSnapshot_SameTreeSameSHA` |
| scrub, fsstore | `TestScrub_SecretSplitAcrossChunks`, `TestScrub_Base64AndURLEncodedForms`, `TestScrub_ResumeAtCutPointMatchesContinuous`, `TestLog_SecretSpanningPosts`, `TestLog_DroppedAckReplaysWithoutDuplication`, `TestLog_CrashBetweenAppendAndCommit_TruncatesAndReplays`, `TestLog_TailFlushedAtEnd`, `TestArtifacts_AttemptScoped_NoLeakAcrossRetry`, `TestArtifacts_ReadRejectsSymlinkEscape`, `TestExtract_RejectsZipSlipLinksAndBomb` |
| hub: states | `TestHub_PassAndCacheHit`, `TestHub_JobFailureIsNotRetried`, `TestHub_InfraErrorRetriesOnceElsewhere`, `TestHub_RetryNeverErrors`, `TestHub_DAGUnblocksDependent`, `TestHub_DepFailureSkipsWholeSubtree`, `TestHub_CachedChildSkippedWhenParentFails`, `TestHub_UnsolicitedVendorCancelIsErroredNotRetried`, `TestHub_QueueTimeoutNoProvider`, `TestHub_RateLimitCoolsProviderDown` |
| hub: cancel, supersede | `TestHub_SupersedeAppliedAtReadinessByIDOrder`, `TestSubmit_DelayedRetryNeverSupersedesNewer`, `TestHub_SupersededRunLateSuccessWritesNoCacheNoGreen`, `TestHub_CanceledAttemptObservedUntilTerminal_BillsMinutes`, `TestHub_CancelReleasesReservedQuota` |
| hub: recovery (I5) | `TestHub_RestartRehydratesLiveAttempts`, `TestHub_RestartRehydratesDispatchingAttempt`, `TestHub_AmbiguousDispatchUnresolvedIsNotRedispatched`, `TestHub_PollAndDownloadFailuresRetrySameHandle`, `TestHub_SpillDeadlineWakesSchedulerWithoutEvents`, `TestHub_SchedulerNeverBlocksOnSlowDispatch`, `TestHub_StartupSeedsAndProbes` |
| hub: source and cache (I4) | `TestSubmit_HashComputedFromPinnedCommitOnly`, `TestSource_NoLegBeforeReady`, `TestSource_CrashAfterFetchBeforeReady_Recovers`, `TestSource_AbandonedUploadExpires`, `TestCache_MissWhenArtifactsExpired`, `TestCache_MappedResultNotStoredUnlessEquivalent`, `TestLog_FollowCapsAt25sAndResumes` |
| worker protocol (I6) | `TestSync_AssignAckRenewExpire`, `TestSync_OneHeldPerSession`, `TestLease_LostAssignReplyIsReplayed`, `TestLease_ExpiryRacesRenewal`, `TestLease_StaleSessionResultRejected`, `TestLease_OldBootHelloAfterNewBootRejected`, `TestLease_HubExpiryNeverPrecedesWorkerDeadline` (every send/receive ordering, fake clock), `TestLogs_AppendIsIdempotentByOffset`, `TestAuthz_WorkerCannotTouchForeignLease`, `TestWorker_ArtifactPathTraversalRejected`, `TestHub_RestartReconcilesRunningAndUnknownLeases` |
| slice | `TestSlice_SubmitBundleLeaseResult` (real repository, unpushed commit, real HTTP), `TestSlice_LostDispatchReplyRestart_ExactlyOneBuild` (fake vendor accepts the POST and drops the reply; hub restarts; the vendor saw one build), `TestSlice_HubRestartMidLease`, `TestSlice_ConcurrentSubmissionsOfOneCommit` |
| conformance | `providertest` passes for `mock` and `worker` |

```sh
go test ./internal/... -count=1
go test ./test/slice -count=1 -race
go run ./cmd/ciproxy hub --config testdata/hub-empty.yaml &   # then:
curl -fsS http://127.0.0.1:7878/healthz && curl -fsS -H "Authorization: Bearer test" http://127.0.0.1:7878/v1/status
```

**W-M1:** no affinity table; no ORM, query builder or migration framework; no event bus (a wake channel, and a version counter per run); the scheduler stays one goroutine; `mock` is not a user-facing provider type; no blob in SQLite; the fake worker lives in `test/slice` and is never imported by production code; no `workerd`, `execjob` or vendor HTTP code yet.

**Checkpoint C1 (architect review; contracts freeze here).** The slice tests pass on the integrated head. Every transition of §4.1 and every row of the §4.2 table has a test. `router.Rank` has no IO. Whatever U1.1–U1.10 had to change in the provisional contracts is folded back into `DESIGN.md` in one note. From here, `provider`, `wire`, `schema.sql` and the store API change only through R6.

## M2 — The real worker and the client

Goal: `ciproxy run fast` on a local unpushed commit executes on a real worker on all three operating systems and returns the real exit code.

| Unit | Owns | Deliverable | After |
|---|---|---|---|
| U2.0 execution contracts (serial) | `internal/execjob/api.go`, `internal/contain/api.go`, `internal/wire/result.go` | `Spec`, `Run`, `Result`; `Start`, `Kill`, `Sweep`; the result file of §3.2 | C1 |
| U2.1 workspace | `internal/workspace/` | Mirror fetch from a lease bundle, worktree allocation, `clean` and `reuse` rules, cache paths | U2.0 |
| U2.3a containment and load | `internal/contain/`, `internal/sysload/` | Process trees per §6.4 on unix, Windows and Docker; journal and sweep; load samples | U2.0 |
| U2.2 execjob and `exec` | `internal/execjob/`, `internal/cli/exec.go` | Script steps, env allowlist, timeout, container mode, artifact collection, result file, `--plan`, `--expect-sha` | U2.3a |
| U2.3b worker daemon | `internal/workerd/`, `internal/cli/worker.go` | Session and sync loop, self-fence, log spool and rewind, lease journal, backpressure | U2.1, U2.2, U2.3a |
| U2.4 client | `internal/cli/{run,cancel,status,providers,init,hubclient,output}.go` | Submit with `submission_id`, bundle upload with one full retry, log loop by offset, `--attach`, `--json`, exit codes; `init` manifest skeleton and `--local` | U2.0 |
| U2.5 e2e | `test/e2e/` (build tag `e2e`) | Builds the binary; real hub and worker on a random port under a temp `CIPROXY_HOME`; drives the CLI | U2.3b, U2.4 |

Waves: {U2.1, U2.3a, U2.4} → U2.2 → U2.3b → U2.5. No unit imports a sibling that is still being written.

| Area | Tests |
|---|---|
| workspace | `TestWorkspace_CleanKeepsDeclaredCaches`, `TestWorkspace_ReuseKeepsIgnored`, `TestWorkspace_LowestFreeIndex` |
| contain (executed natively on each OS) | `TestContain_TimeoutKillsGrandchild`, `TestContain_ImmediateChildSpawnDies` (a job whose first act is to spawn a grandchild), `TestContain_AssignFailureFailsClosed` (Windows), `TestContain_CancelRacingContainerCreate`, `TestSweep_UnrelatedProcessSurvives`, `TestSweep_SurvivingContainerRemoved` |
| execjob | `TestRun_ExitCodePassthrough`, `TestRun_OnlyAllowlistedEnv`, `TestRun_CollectsArtifactGlobs_NoSymlinks`, `TestRun_Container`, `TestExec_ExpectSHAMismatchExits86`, `TestExec_WritesResultFileOnEveryOutcome`, `TestExec_PlanEmitsKeyAndRestoreKey` |
| workerd | `TestWorker_SelfFencesAtLocalDeadline`, `TestWorker_RestartSweepsAndStartsNewSession`, `TestWorker_KillsUnknownLease`, `TestWorker_RewindsSpoolOn409`, `TestWorker_NotAcceptingUnderLoad` |
| client | `TestRun_ExitCodeMapping`, `TestRun_JSONContractAndStderrLogs`, `TestRun_GroupLogPrefix`, `TestRun_AttachNeverCancels`, `TestCancel_CancelsRun`, `TestInit_SkeletonIsValidManifest`, `TestInit_LocalWritesConfigOnce` |
| e2e | `TestE2E_RunPassStreamsLogsAndFetchesArtifacts`, `TestE2E_FailingJobExitCode`, `TestE2E_SecondRunIsCached`, `TestE2E_DeclaredCacheStaysWarm`, `TestE2E_DirtySnapshotRuns`, `TestE2E_DetachThenAttach`, `TestE2E_KillWorkerMidJobRetriesOrErrors`, `TestE2E_InterruptCancelsRemoteProcess`, `TestE2E_SecretNeverInLogArgvOrDB`, `TestE2E_AssignAndLogLatency` (records both numbers) |
| conformance | `providertest` passes for `worker` against the real daemon |

```sh
go test ./internal/workspace ./internal/contain ./internal/execjob ./internal/workerd ./internal/sysload ./internal/cli -count=1
make gate
# manual smoke in any git repository containing a .ciproxy.yaml:
ciproxy init --local && ciproxy hub & ciproxy worker & ciproxy run fast; echo "exit=$?"; ciproxy status; ciproxy exec fast
```

Docker tests skip with a logged reason where no daemon exists, and are reported as **skipped**.
**W-M2:** no WebSocket; no resumption of jobs across a worker restart; no Docker SDK and no image management beyond `docker run`; no remote build-cache sync; no gopsutil; one platform and one process per worker ID; containment is written to §6.4 on every platform from the first commit, not after a failing test.

**Checkpoint C2 (architect review).** Two numbers from `TestE2E_AssignAndLogLatency`, reported separately: assignment wake-up p95 under 1s, log line to client p95 under 2s. Only the first can reopen bet B6. Secrets absent from argv, disk and logs. Containment tests **executed** on Linux, macOS and Windows.

## M3 — Hosted adapters, remote refs, commit status

Goal: the same job spills to GitHub Actions, Xcode Cloud or Codemagic without any hub branch on provider type, and any leg can gate a pull request.

Verified vendor facts (DESIGN §7.2–7.4) enter as fixtures in U3.0. An item still marked `⚠ verify` is checked against current vendor documentation by its unit, recorded with the date in `docs/providers/<name>.md`, and a contradiction is an R6 note. Its designed fallback (`ErrUnsupported`) is implemented either way.

| Unit | Owns | Deliverable | After |
|---|---|---|---|
| U3.0 stub contract (serial) | `internal/stubs/contract.go`, `internal/provider/httpx.go`, `testdata/vendor/` | Frozen names: stub inputs, run-name format, artifact name, Codemagic variables, result file. Origin-pinned HTTP client. Fixtures of the verified facts | C2 |
| U3.1 remote refs and preflight | `internal/gitx/remote.go`, `internal/secretscan/`, `internal/hub/remote.go` | Fetch heads, the `RefNeed` ladder, blob preflight, compare-and-set push and delete, owned-row janitor (§5.4) | U3.0 |
| U3.2 github-actions | `internal/provider/githubactions/`, `internal/ghstatus/` | Dispatch with run details, run-name `Reconcile`, ETag polling, logs, artifacts, status client | U3.0 |
| U3.3 xcode-cloud | `internal/provider/xcodecloud/` | ES256 JWT, discovery in `Probe`, ref-index wait, build run, `ObservedCommit`, `Reconcile` by owned ref | U3.0 |
| U3.4 codemagic | `internal/provider/codemagic/` | Trigger, poll, cancel (200 and 208), `Reconcile`, logs, artifacts | U3.0 |
| U3.5 | retired | The `external` runner is deferred to v0.2; the number is kept so v1 references stay unambiguous | |
| U3.6 stubs | `internal/cli/init_stubs.go`, `internal/stubs/` | `init --stub` and `--install`: GitHub Actions and Codemagic stubs (about 60 lines each, both install modes, per-job secrets); push-trigger warning. The two flags are wired into `init.go` by the orchestrator | U3.0 |
| U3.7 hosted integration (serial) | `internal/hub/status.go`, `internal/hub/hosted_test.go` | Status outbox; hub-level hosted tests against the adapters' fake vendors | U3.1–U3.6 |

| Area | Tests (vendor APIs are `httptest` fakes; the SCM remote is a local bare repository) |
|---|---|
| remote refs (I7) | `TestRef_ReachableNeedsNoPush`, `TestRef_ReachabilityIgnoresCiproxyNamespace`, `TestRef_TipReuseOnlyForGuardedProviders`, `TestRef_PushIsCreateOnly`, `TestRef_LostPushReplyReconciles`, `TestRef_NotDeletedUntilRunTerminal` (two DAG waves and a retry), `TestRef_MovedRefNotDeleted`, `TestRef_RestartDuringCleanupCompletes`, `TestRef_JanitorIgnoresUnownedRefs`, `TestRef_RejectedPushFallsBackToWorkers`, `TestRef_TokenNeverInArgvOrURL`, `TestRouter_NoOptInExcludesPushNeedingProviders` |
| preflight | `TestScan_FetchesRemoteHeadsFirst` (remote ahead of the client's base), `TestScan_BlocksConfiguredSecretValue`, `TestScan_BlocksPrivateKeyAndDenylistedFile`, `TestScan_CoversMergeAndBinaryBlobs`, `TestScan_IgnoresAlreadyPublishedCommits`, `TestScan_HitKeepsWorkersEligible` |
| credentials (I8) | `TestHTTP_OffOriginRedirectAndDownloadCarryNoCredential` (second origin), `TestInit_SecretsScopedToJob`, `TestStore_NoCredentialInHandleOrError` |
| github-actions | `TestGHA_ReturnRunDetailsPrimary_204FallsBackToRunName`, `TestGHA_ReconcileFindsByRunName`, `TestGHA_RateLimitHeadersSetCooldown`, `TestGHA_ArtifactZipSlipRejected`, `TestGHA_BilledMinutesWeighted`, `TestStatus_PostsPerJobAndGroup_Skips422`, `TestStatus_NoSuccessForCanceledLeg` |
| typed result | `TestResult_Script86IsFailed`, `TestResult_SHAMismatchIsInfra`, `TestResult_MissingFileIsSetupInfra` |
| xcode-cloud | `TestASC_JWTVerifiesWithPublicKey_RawRS`, `TestASC_WaitsForGitReference`, `TestASC_CommitCheckedInPollOncePopulated`, `TestASC_StatusMapping`, `TestASC_CancelUnsupportedKeepsPollingAndBilling`, `TestASC_ReconcileByOwnedRef` |
| codemagic | `TestCM_TriggerPollArtifacts`, `TestCM_StatusMapping`, `TestCM_CancelHandles208`, `TestCM_ReconcileExactlyOneElseUnknown` |
| init | `TestInit_GoldenStubs`, `TestInit_DoesNotOverwriteWithoutForce`, `TestStub_ContractMatchesAdapters` (adapter tests read the generated stub) |
| hub, hosted (U3.7) | `TestHub_HostedSpillover_WorkerBusyToHosted`, `TestHub_HostedLostDispatchReply_ExactlyOneBuild`, `TestHub_HostedSourceMismatchKeepsPollingThenInfra`, `TestHub_HostedArtifactFailureNeverReruns` |
| conformance | `providertest` passes for `githubactions`, `xcodecloud`, `codemagic` |

```sh
go test ./internal/gitx ./internal/secretscan ./internal/provider/... ./internal/ghstatus ./internal/stubs ./internal/hub -count=1
make gate
ciproxy init --stub github-actions,codemagic --install source@<rev> && git diff --stat   # in a scratch repository
```

Live smokes need the owner's credentials and an opted-in repository. They are run by hand and reported as **not run** otherwise:
`ciproxy providers --probe gha`; `ciproxy run fast --provider gha --report` with the `source@<rev>` stub; for Xcode Cloud, publish one owned ref and record how long indexing takes (the only proof of A3).

**W-M3:** no go-github, JWT or zip helper modules; no webhook receiver or PR watcher; no Check Runs or GitHub App; no billing-API reconciliation; no plugin runner; no hub-held secret sent to a hosted provider; no sweep of the `_ciproxy/` namespace; an adapter that needs a hub special case, or grows past 500 lines, means the interface is wrong: ask the architect instead of growing it.

**Checkpoint C3 (architect review).** All four adapters pass `providertest`. The hub has no branch on provider type (only on `Info` fields). The bare-repository tests leave no ref behind and delete none they did not create.

## M4 — Release, security audit, docs, dogfood

Goal: a v0.1.0 a stranger can install, trust and extend.

| Unit | Owns | Deliverable |
|---|---|---|
| U4.1 release | `Makefile` (`dist`), `.github/workflows/release.yml`, `internal/cli/version.go` | Five archives plus `SHA256SUMS`, version stamped with `-ldflags -X`, workflow runs on a tag the owner pushes; stub default switches to install mode `release` |
| U4.2 security audit | `docs/security.md`, `test/security/` (tag `e2e`) | Threat model from DESIGN §6 and a test per claim: authorization matrix for client and worker tokens, stale-session rejection, non-loopback listen refused without TLS, traversal on artifact routes, credentials absent from argv, logs, handles and the DB file, 0600 checks, `govulncheck` clean |
| U4.3 docs | `README.md`, `docs/{architecture,manifest,config}.md`, `docs/providers/*.md`, `docs/service/` | Five-minute quickstart built on `init --local`; every manifest and config field; per-provider setup, gotchas and the operator duties of §5.4; the limits of §6.3; example systemd, launchd and Windows task definitions |
| U4.4 dogfood | `.ciproxy.yaml`, generated stub, `scripts/dogfood.sh` | The project's own `fast` (vet, test) and `cross` (five-target build) jobs. The script starts an ephemeral hub and worker under a temp `CIPROXY_HOME`; it assumes no host state |

```sh
make gate && make dist && (cd dist && shasum -a 256 -c SHA256SUMS)
go run golang.org/x/vuln/cmd/govulncheck@latest ./...
scripts/check-hygiene.sh && scripts/dogfood.sh
```

Acceptance: the commands above pass; every binary in `dist/` reports the tag as its version; the README quickstart, followed literally on a clean machine, reaches a green `ciproxy run fast`.
**W-M4:** no new features, only fixes the audit demands; docs describe what exists and nothing planned beyond the §8 outline; tagging and publishing are the owner's actions.

## M5 — v0.2 outline (not planned in detail)

| Item | Entry condition |
|---|---|
| `external` plugin runner (DESIGN §8.1) | All four built-in adapters pass `providertest`; the example plugin must pass it too |
| `azure-vm` with `PowerController` | Additive on `worker`; router wake penalty |
| `circleci`, `azure-devops`, `gitlab` | One package each; stubs added to `init` |
| Dashboard, metrics, poll-based triggers, billing reconciliation, adoption of `unknown` attempts | After v0.1 field use |

## Invariants and the tests that hold them

| Invariant | Held by |
|---|---|
| I1, I3 | `TestStore_*`, `TestLedger_RepeatedTerminalPollBillsOnce` |
| I2 | `TestHub_SchedulerNeverBlocksOnSlowDispatch`, `TestHub_SpillDeadlineWakesSchedulerWithoutEvents` |
| I4 | `TestSource_NoLegBeforeReady`, `TestSubmit_HashComputedFromPinnedCommitOnly`, `TestBundle_WrongSHARejected` |
| I5 | `TestSlice_LostDispatchReplyRestart_ExactlyOneBuild`, `TestHub_AmbiguousDispatchUnresolvedIsNotRedispatched`, `TestHub_HostedArtifactFailureNeverReruns` |
| I6 | `TestLease_HubExpiryNeverPrecedesWorkerDeadline`, `TestWorker_SelfFencesAtLocalDeadline`, `TestLease_StaleSessionResultRejected` |
| I7 | `TestRef_MovedRefNotDeleted`, `TestRef_JanitorIgnoresUnownedRefs`, `TestRef_NotDeletedUntilRunTerminal` |
| I8 | `TestHTTP_OffOriginRedirectAndDownloadCarryNoCredential`, `TestRef_TokenNeverInArgvOrURL`, `TestE2E_SecretNeverInLogArgvOrDB`, `TestStore_NoCredentialInHandleOrError` |

## Assumptions and what would disprove them

| # | Assumption | Disproved by | Fallback |
|---|---|---|---|
| A1 | The pure-Go SQLite driver links and passes on all five targets | U0.2 in M0 | Stop: revisit storage before any other work |
| A2 | `go.yaml.in/yaml/v3` rejects unknown fields strictly | `TestParse_RejectsUnknownField` in U1.1 | Validate keys against the schema by hand |
| A3 | App Store Connect indexes a pushed branch within 3 minutes | M3 live smoke | Raise `ref_sync_timeout` |
| A4 | Long-poll gives sub-second assignment | C2, first number | A WebSocket channel carrying the same `wire` messages |
| A5 | A suspended Windows process can be resumed with documented thread APIs under `CGO_ENABLED=0` | U2.3a, executed on Windows CI | Create the process directly inside the job with a process-thread attribute list |
| A6 | The Xcode Cloud and Codemagic list endpoints can isolate one build for `Reconcile` | U3.3 and U3.4 against vendor documentation | `ErrUnsupported`: the attempt becomes `unknown`, never redispatched |
| A7 | A 45s worker fence against a 60s hub expiry is enough margin for kill latency | `TestWorker_SelfFencesAtLocalDeadline`, C2 | Widen the gap; it is two constants |
