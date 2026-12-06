## What and why

<!-- What this changes and the problem it solves. Link the issue: "Fixes #123". -->

## How it was verified

<!-- Commands you ran and their result, e.g. `make check` (passed). Say what you did not run. -->

## Checklist

- [ ] `make check` passes (including `scripts/check-hygiene.sh`)
- [ ] No new Go modules, and nothing from the [non-goals](https://github.com/SaadoGit/ciproxy/blob/main/docs/DESIGN.md#9-explicit-v01-non-goals-watchdog-guardrails) without an accepted design change
- [ ] No personal data: hostnames, usernames, paths, IPs, emails or tokens (placeholders only)
- [ ] Docs updated for any change to a CLI flag, config or manifest key, route or exit code
