# ciproxy

ciproxy is a multi-provider CI router and control plane. One small hub decides where a CI job runs — on your own
workers, or on hosted CI such as GitHub Actions, Xcode Cloud or Codemagic — and every job runs through the same
executor, so a job is written once and behaves the same everywhere. It is a single static Go binary with no CGO.

**Status: pre-alpha, v0.1 under construction.** The command skeleton exists, but every command except `version`
prints `not implemented` and exits 64.

## Build and test

```sh
make check   # gofmt, go vet on three OSes, tests, five-target cross-build, hygiene script
make build   # bin/ciproxy
```

Requires Go 1.26 or newer. `make check` also runs `scripts/check-hygiene.sh` and builds `internal/store`, which land
with the next milestone-0 units.

## Documents

- [`docs/DESIGN.md`](docs/DESIGN.md): architecture, invariants, schemas and contracts.
- [`docs/IMPLEMENTATION_PLAN.md`](docs/IMPLEMENTATION_PLAN.md): milestones, work units and rules.

## License

Apache License 2.0. See [`LICENSE`](LICENSE).
