# Contributing to ciproxy

Thanks for your interest. Bug reports, platform test results, documentation fixes and well-scoped pull requests are all welcome.

## How the project is run

ciproxy has a single maintainer, [@SaadoGit](https://github.com/SaadoGit), who reviews and merges every change. Nobody else has write access:

- Contributions arrive as pull requests from forks. `main` accepts changes only through pull requests, never by direct push, and release tags can't be moved or deleted.
- A pull request may be closed if it conflicts with the design, adds scope the project has decided against, or would cost more to maintain than it gives. That is not a judgement of the work; open an issue first for anything bigger than a bug fix and you will know before you write code.
- Workflows on pull requests from first-time contributors run only after the maintainer approves them.

## Before you open a pull request

1. **Read the rules.** [`AGENTS.md`](AGENTS.md) lists the non-negotiable rules for humans and coding agents alike. The short version:
   - Only the four direct Go dependencies in [`docs/DESIGN.md`](docs/DESIGN.md) §1. No new modules.
   - `CGO_ENABLED=0`, Go 1.26+.
   - No personal data anywhere: real hostnames, usernames, home paths, IPs, emails or tokens. Use placeholders such as `example-org`, `mac-1`, `hub.example.internal` and `dev@example.com`.
   - Tests use real `git`, real file-backed SQLite and `httptest` fakes. Never mock the store, and no test sleeps longer than 2 s.
2. **Check scope.** Features listed as non-goals in [`docs/DESIGN.md`](docs/DESIGN.md) §9 need an accepted design change first. Changes to an observable contract (CLI flags, config or manifest keys, routes, exit codes, tables, the `Provider` interface) need one too.
3. **Run the checks.**

   ```sh
   make check   # gofmt, go vet on three OSes, unit tests, five-target cross-build, hygiene
   make gate    # check + the e2e and security suites (for larger changes)
   ```

   `scripts/check-hygiene.sh` must pass. It is part of `make check` and of CI.
4. **Keep the pull request focused.** One change per pull request, with a description of what changed and why, and what you ran to verify it. Delete what your change replaces in the same pull request.

## Where to start reading

| You want to | Read |
|---|---|
| Use ciproxy | [`README.md`](README.md), then [`docs/manifest.md`](docs/manifest.md) and [`docs/config.md`](docs/config.md) |
| Understand the internals | [`docs/architecture.md`](docs/architecture.md), then [`docs/DESIGN.md`](docs/DESIGN.md) |
| Add a provider | [`docs/DESIGN.md`](docs/DESIGN.md) §3 (the `Provider` interface) and an existing adapter under `internal/provider/` |
| Know why something is the way it is | [`docs/reconciliation.md`](docs/reconciliation.md), the decision log |

`docs/IMPLEMENTATION_PLAN.md` and `docs/reconciliation.md` record how v0.1 was built and decided. They are history and context, not required reading for a first contribution.

## Security issues

Never report a vulnerability in a public issue or pull request. See [`SECURITY.md`](SECURITY.md).

## License

By contributing, you agree that your contribution is licensed under the [Apache License 2.0](LICENSE), the project's license.
