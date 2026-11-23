# ciproxy — Agent & Contributor Rules

`ciproxy` is a clean, open-source Go multi-provider CI router and control plane (Apache-2.0, `CGO_ENABLED=0`, Go 1.26+).

## Source of Truth
- **Architecture & contracts:** `docs/DESIGN.md` (invariants `I1`–`I8`, schemas, SQLite DDL, `Provider` interface, wire protocol, trust zones, and v0.1 non-goals `§9`).
- **Execution plan & rules:** `docs/IMPLEMENTATION_PLAN.md` (roles, rules `R1`–`R7`, watchdog rules `W1`–`W7`, milestones `M0`–`M4`, named acceptance tests).
- **Review decision log:** `docs/reconciliation.md`.

## Non-Negotiable Rules
1. **Zero personal data (W7):** Never put real hostnames, usernames, home paths, private repo names, overlay-network names, emails, or credentials anywhere in code, tests, fixtures, commit messages, or docs. Use placeholders (`example-org`, `example-app`, `mac-1`, `hub.example.internal`, `dev@example.com`).
2. **Direct dependency allowlist (W1):** Only the four direct modules named in `docs/DESIGN.md` §1 (`modernc.org/sqlite`, `go.yaml.in/yaml/v3`, `github.com/bmatcuk/doublestar/v4`, `golang.org/x/sys`). Never add cobra, viper, go-git, Docker SDK, go-github, JWT, WebSocket, or gopsutil libraries.
3. **Zero scope creep (W2):** Build nothing listed in `docs/DESIGN.md` §9 (v0.1 non-goals), including the `external` plugin runner and `PowerController`.
4. **Contract discipline (R1, R6, W3):** Contracts are provisional during M1 and freeze at Checkpoint C1. After C1, any change to an observable contract (tables/states, DTOs, routes, CLI commands/flags, config/manifest keys, exit codes, `Provider` interface) or trust boundary requires a written design-change note approved before coding.
5. **Single state owner & non-blocking scheduler (W5):** The scheduler goroutine never blocks on network, git, or provider IO. Adapters start no goroutines and hold no job state outside `Handle.Data`. `router` and `quota` do no IO and read no clock. No IO inside SQLite transactions.
6. **Real behavioral tests (R5, R7):** Use real `git` in `t.TempDir()`, real file-backed SQLite (never mock `store`), `httptest` fakes for vendor APIs, and an injected clock. No test sleeps longer than 2s. Label all evidence honestly (`executed`, `cross-built`, `skipped`, `not run`).
7. **Ownership & focus (R2):** Unit sessions edit only their assigned paths, run their named tests (never the full milestone gate), and do not spawn subagents. Ship working, tested acceptance criteria — do not waste turns on speculative edge cases or unrequested abstractions.
8. **Git safety:** Never force-push, never use `--no-verify`, never tag or push to a remote unless explicitly instructed by the project owner.
