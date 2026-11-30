-- Hub schema, DESIGN §2.3 verbatim. Times are unix seconds on the hub's clock.
-- PRAGMA user_version is set by the migration code, not here.

CREATE TABLE runs (
  id TEXT PRIMARY KEY, submission_id TEXT NOT NULL UNIQUE,
  project TEXT NOT NULL, target TEXT NOT NULL, branch TEXT NOT NULL DEFAULT '',
  commit_sha TEXT NOT NULL, tree_sha TEXT NOT NULL DEFAULT '',
  source_state TEXT NOT NULL CHECK (source_state IN ('pending','ready','failed')),
  state TEXT NOT NULL CHECK (state IN ('active','passed','failed','errored','canceled')),
  cancel_reason TEXT NOT NULL DEFAULT '',      -- user | superseded
  superseded_by TEXT REFERENCES runs(id), error TEXT NOT NULL DEFAULT '',   -- manifest | source_timeout | …
  flags_json TEXT NOT NULL DEFAULT '{}',       -- no_cache, no_supersede, provider, report, skip_preflight
  remote_json TEXT NOT NULL DEFAULT '{}',      -- reachable, tip, owned, push_block (§5.4)
  version INTEGER NOT NULL DEFAULT 0,          -- bumped by every transition; the long-poll key
  created_at INTEGER NOT NULL, finished_at INTEGER,
  title TEXT NOT NULL DEFAULT '', description TEXT NOT NULL DEFAULT '',   -- redacted by the hub (R6-3)
  client TEXT NOT NULL DEFAULT '');            -- hub.clients[].name of the submitting token
CREATE INDEX runs_active ON runs(project, branch, target) WHERE state = 'active';

CREATE TABLE legs (
  id TEXT PRIMARY KEY, run_id TEXT NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
  job TEXT NOT NULL, job_json TEXT NOT NULL,   -- effective job, parsed by the hub from the pinned commit
  input_hash TEXT NOT NULL, cacheable INTEGER NOT NULL, after_json TEXT NOT NULL DEFAULT '[]',
  state TEXT NOT NULL CHECK (state IN ('blocked','queued','assigned','running','passed','failed','errored','canceled','skipped')),
  reason TEXT NOT NULL DEFAULT '',             -- cached | dep_failed | superseded | user | no_provider | retries_exhausted
                                               -- | timeout | provider_canceled | outcome_unknown | dispatch_unknown
  attempt_id TEXT,                             -- current attempt while assigned or running
  result_attempt_id TEXT,                      -- attempt whose log and artifacts this leg serves (own, or the cached one)
  excluded_provider TEXT NOT NULL DEFAULT '', exit_code INTEGER, status_reported TEXT NOT NULL DEFAULT '',
  runnable_at INTEGER, finished_at INTEGER, UNIQUE (run_id, job));
CREATE INDEX legs_queued ON legs(runnable_at) WHERE state = 'queued';

CREATE TABLE attempts (
  id TEXT PRIMARY KEY, leg_id TEXT NOT NULL REFERENCES legs(id) ON DELETE CASCADE, seq INTEGER NOT NULL,
  provider_id TEXT NOT NULL, platform TEXT NOT NULL,
  state TEXT NOT NULL CHECK (state IN ('dispatching','running','passed','failed','infra_error','canceled','lost','unknown')),
  cancel_requested_at INTEGER, err_class TEXT NOT NULL DEFAULT '', err_msg TEXT NOT NULL DEFAULT '',
  external_id TEXT NOT NULL DEFAULT '', external_url TEXT NOT NULL DEFAULT '', handle_json TEXT NOT NULL DEFAULT '{}',
  session_epoch INTEGER NOT NULL DEFAULT 0, lease_acked INTEGER NOT NULL DEFAULT 0, lease_expires_at INTEGER,   -- worker attempts only
  raw_input_offset INTEGER NOT NULL DEFAULT 0, public_log_bytes INTEGER NOT NULL DEFAULT 0, log_complete INTEGER NOT NULL DEFAULT 0,
  artifacts_state TEXT NOT NULL DEFAULT '',    -- '' | complete | incomplete
  reserved_min REAL NOT NULL DEFAULT 0, reserved_period_start INTEGER,
  billed_min REAL NOT NULL DEFAULT 0, billed_estimated INTEGER NOT NULL DEFAULT 0, exit_code INTEGER,
  created_at INTEGER NOT NULL, started_at INTEGER, finished_at INTEGER, UNIQUE (leg_id, seq));
CREATE UNIQUE INDEX attempts_one_live ON attempts(leg_id) WHERE state IN ('dispatching','running');
CREATE INDEX attempts_live ON attempts(provider_id) WHERE state IN ('dispatching','running');
CREATE INDEX attempts_external ON attempts(provider_id, external_id) WHERE external_id != '';   -- §3.3: drop foreign reconcile candidates

CREATE TABLE remote_refs (                      -- refs this hub created; the only refs it may delete
  run_id TEXT PRIMARY KEY REFERENCES runs(id), ref TEXT NOT NULL, sha TEXT NOT NULL,
  state TEXT NOT NULL CHECK (state IN ('intent','pushed','deleting','deleted','moved')),
  created_at INTEGER NOT NULL, deleted_at INTEGER);

CREATE TABLE provider_quotas (
  provider_id TEXT NOT NULL, period_start INTEGER NOT NULL, period_end INTEGER NOT NULL,
  limit_min REAL NOT NULL, used_min REAL NOT NULL DEFAULT 0, reserved_min REAL NOT NULL DEFAULT 0,
  adjusted_at INTEGER, PRIMARY KEY (provider_id, period_start));

CREATE TABLE provider_health (
  provider_id TEXT PRIMARY KEY, healthy INTEGER NOT NULL DEFAULT 1,
  cooldown_until INTEGER NOT NULL DEFAULT 0, cooldown_class TEXT NOT NULL DEFAULT '',
  consecutive_failures INTEGER NOT NULL DEFAULT 0, last_error TEXT NOT NULL DEFAULT '',
  last_probe_at INTEGER, last_ok_at INTEGER, status_json TEXT NOT NULL DEFAULT '{}',
  disabled INTEGER NOT NULL DEFAULT 0);

CREATE TABLE cache_entries (
  project TEXT NOT NULL, job TEXT NOT NULL, input_hash TEXT NOT NULL,
  attempt_id TEXT NOT NULL, provider_id TEXT NOT NULL, commit_sha TEXT NOT NULL,
  created_at INTEGER NOT NULL, expires_at INTEGER NOT NULL, PRIMARY KEY (project, job, input_hash));

CREATE TABLE workers (
  provider_id TEXT PRIMARY KEY, boot_id TEXT NOT NULL DEFAULT '', session_epoch INTEGER NOT NULL DEFAULT 0,
  version TEXT NOT NULL DEFAULT '', os TEXT NOT NULL DEFAULT '', arch TEXT NOT NULL DEFAULT '', docker INTEGER NOT NULL DEFAULT 0,
  tags_json TEXT NOT NULL DEFAULT '[]', slots INTEGER NOT NULL DEFAULT 0, accepting INTEGER NOT NULL DEFAULT 0,
  cpu REAL, mem_free_mb INTEGER, disk_free_mb INTEGER, last_seen_at INTEGER,
  docker_only INTEGER NOT NULL DEFAULT 0, reject_reason TEXT NOT NULL DEFAULT '',
  container_platform TEXT NOT NULL DEFAULT '');

CREATE TABLE dynamic_providers (
  id TEXT PRIMARY KEY,
  trust TEXT NOT NULL CHECK (trust IN ('hosted-ci','private-vm','local')),
  priority INTEGER NOT NULL DEFAULT 0,
  token_hash TEXT NOT NULL UNIQUE,
  power_json TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL);
