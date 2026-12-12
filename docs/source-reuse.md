# Reuse the pinned source on a worker

A worker can already list commit IDs it holds in its project mirror. When that list
contains the exact commit pinned for a run, sending all of its Git history again
wastes time and bandwidth on every part of a distributed job.

## Behavior

Keep the existing authenticated lease request, session checks, run pin and Git
bundle format. For an exact match, the hub returns a small incremental Git
bundle that names the pinned commit as a prerequisite and advertises the new
run ref at that same commit. Git generates the empty pack. The worker verifies
the prerequisite locally and fetches the run ref before the usual clean checkout.

A stale mirror fails Git verification. The existing worker retries once without
its list of tips and receives a full bundle. A missing run pin still fails.
Other incremental transfers and client uploads retain their existing behavior.

There is no schema, flag, response code, permission, or worker upgrade involved.
Only the hub implementation changes. The change includes no deployment.

## Verification

Exercise a real Git repository with a large file, a warm mirror, an empty mirror,
and distinct run IDs for the same commit. Require a small transfer, the exact new
pin on the warm mirror, refusal on the empty mirror followed by a successful
full retry, and failure for an absent pin. Preserve the existing upload and
ordinary incremental transfer checks.
