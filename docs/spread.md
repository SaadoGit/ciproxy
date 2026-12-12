# R6-12 · Distributed tests in one persistent run

Approved by the project owner on 2026-12-12 before implementation. A project can divide a test suite among several workers without changing how
the caller starts, watches or cancels a run. The hub owns the work after submission, including if the
submitting computer disconnects.

## Example

```yaml
version: 1
project: example-app
jobs:
  tests:
    requires: {os: linux, min_trust: private-vm}
    shards: 3
    run:
      - ./scripts/test-part "$CIPROXY_SHARD_INDEX" "$CIPROXY_SHARD_COUNT"
  package:
    after: [tests]
    run: ["./scripts/package"]
```

Running `ciproxy run package` creates one run for one commit. The dashboard and CLI show
`tests--1-of-3`, `tests--2-of-3` and `tests--3-of-3`, followed by `package` only if all three pass.
`--detach`, `--attach`, cancellation and the existing run status work as for any multi-job run.
The project partitions tests and checks coverage. The hub cannot infer which tests an arbitrary command
should execute. A command that ignores both variables runs the whole suite three times.

## Contract

- The only new manifest key is an optional integer `jobs.<name>.shards`, from 1 to 32. Omitted or 1
  keeps today's job, name, environment, cache key and routing. Higher values opt into test partitioning.
  No general build matrix, templates, job-to-job file transfer or remote build cache.
- Expand once when resolving the manifest. All parts inherit the same command, requirements,
  prerequisites, inputs, timeout, retry and artifact rules. Set the two decimal environment variables
  above, numbered from 1. Reject conflicting variable or secret names, invalid counts and generated
  names that collide with jobs or groups. Groups and downstream dependencies refer to the logical job.
  Local execution of a multi-part job must specify a concrete part, never silently run just one.
- Use the existing durable leg and attempt records. Names and the effective environment separate caches,
  workspaces, logs and artifact folders by part and count. No new database, API or worker protocol fields.
  Restart recovers the original set of legs. A lost worker follows the normal infrastructure retry policy
  for that part. A test failure stays a failure. Cancel or supersede affects the whole run.
- Prefer the least-used eligible, available native workers for sibling parts of the same job in this run.
  Honor existing priority among ties. Use a second slot on a worker or queue if necessary. A provider pin,
  trust, tags, platform, secret restrictions, health and capacity remain binding. Do not spread onto paid
  providers just to gain parallelism. Restrict this first version to worker providers.
- Update the hub and submitting CLI before enabling the key. Older parsers reject the new key. Workers
  receive ordinary jobs with environment variables. No deployment is included in the implementation PR.

## Acceptance

Use three workers with distinct priorities, including a multi-slot worker. Check actual spread, fewer
available workers, repeated scheduling passes, pinning and trust exclusions. Verify all-part success,
a failed part blocking a dependent job, cancellation, restart, stale/lost attempts, cache separation,
manifest errors, local execution, artifact directories and unchanged ordinary jobs. Use real temporary
Git repositories, SQLite and the existing worker test harness. Run a real timed project experiment
separately from these product tests. Report wall time including setup and delivery as well as test time.
