Only report to me in ASD-STE100 Simplified Technical English.

## Agent skills

### Issue tracker

Issues and PRDs are tracked in GitHub Issues. See `docs/agents/issue-tracker.md`.

### Triage labels

The repository uses the five default triage labels. See `docs/agents/triage-labels.md`.

### Domain docs

This is a single-context project using root `GLOSSARY.md` and `docs/adr/`. See `docs/agents/domain.md`.

### Verification

Use the `verify-database` skill to launch the server and prove user-visible behavior with evidence. Read `.agents/skills/verify-database/features/README.md` before you drive the product.

For an isolated checkout, follow [Develop in a container](README.md#develop-in-a-container).
Inside the dev image, run `./scripts/verify-dev.sh` from `/workspace`.
The image sets `TLA2TOOLS` for the formal checks in `.agents/skills/verify-*/run`.
Use the TLC output and the Go probe results directly. The external `/statechart`
skill is optional for diagrams.

### Resource-safe local verification

Fleet shares one 8-core macOS host with other repositories. Leave capacity for
the other repositories. For heavy local Go verification and mutation tests,
limit Go to two runtime processors and two concurrent package jobs:

```bash
GOMAXPROCS=2 GOFLAGS='-p=2' make quality
GOMAXPROCS=2 GOFLAGS='-p=2' make mutation-lines
```

Use `make mutation-lines` when only production Go files change. Use `make mutation` when `Makefile`, `go.mod`, `go.sum`, `.github/workflows/ci.yml`, `scripts/ci/`, `scripts/mutation-threshold.sh`, `scripts/test-mutation-threshold.sh`, or `testdata/mutation-threshold/` change (matching `scripts/ci/mutation.py`). Do not rerun the full local mutation suite after an already-passing run if no production lines changed; let CI run the authoritative PR gate.

Run only one fuzz campaign at a time. Name one package and one fuzz target,
and limit the campaign to 30 seconds. For example:

```bash
GOMAXPROCS=2 GOFLAGS='-p=2' go test ./internal/storage -run '^$' -fuzz '^FuzzWALPayloadRoundTrip$' -fuzztime=30s
```

`go test ./...` and `make test` run fuzz seed inputs as ordinary tests. They do
not start fuzz campaigns. Do not call these ordinary test runs fuzz campaigns.

### Cleanup / litterbug rule

Before stopping or handing off, delete disposable artifacts created by your work (temporary test directories, binaries, logs, and generated reports); do not move them to Trash. Never remove pre-existing or unowned files, dirty worktrees, or shared caches without explicit approval. Report every remaining generated artifact over 100 MB with its path and size.

### Rule enforcement table

| Rule | Enforcer |
| --- | --- |
| Go formatting (`gofmt`) | `make fmt-check` and CI `lint` |
| No `messgo` codesize or design violations in production Go | `make messgo`, CI `lint`, and `test/qualitygate/messgo_test.go` |
| Static analysis (`go vet`) | `make vet` and CI `typecheck` |
| Race-free unit, blackbox, and qualitygate tests | `make test` and CI `tests` (`scripts/ci/affected.py`) |
| Go Report Card grade A+ (> 90%) | `make goreportcard` and CI `Enforce A+ grade` |
| Zero known Go vulnerabilities | `make vulncheck` and CI `govulncheck` |
| Changed production lines meet 80% MSI and covered MSI with pinned `mutago`, `--per-test`, warm `GOCACHE`, and merge-base diff | `make mutation-lines`, `make mutation`, `scripts/test-mutation-threshold.sh`, and CI `mutation` (`scripts/ci/mutation.py`) |
| Go `exec.Command`/`exec.CommandContext`, Python AST `go build`/`go list` calls, and pinned build/list commands in `Makefile`, Dockerfiles, and `scripts/*.sh` disable VCS stamping (`-buildvcs=false`) so git worktrees succeed | `test/qualitygate/buildvcs_test.go` (`TestGoBuildInvocationsDisableVCSStamping`) in `make quality` and CI `lint` on every PR |
| Every Issue #1 conformance story maps to a real test or file | `test/qualitygate/conformance_evidence_test.go` |
| Limit local Go verification to `GOMAXPROCS=2 GOFLAGS='-p=2'` and 30-second single-target fuzz campaigns | Judgment call (shared host capacity) |
| Delete disposable local artifacts before handoff | Judgment call (review before finish) |

## Cursor Cloud specific instructions

This is a single-binary Go database server (MySQL wire protocol). All standard commands live in the `Makefile` and `README.md`; use those rather than duplicating them here.

- Toolchain: `go.mod` pins the Go toolchain. It also meets the `messgo` quality tool requirement of `go >= 1.26`. With `GOTOOLCHAIN=auto`, Go downloads that toolchain when required. The first `make messgo` or `make quality` run also needs network access to fetch `messgo@v0.2.0`.
- Quality gate: `make quality` = `fmt-check vet test build messgo vulncheck`. `make test` runs with `-race`; the `test/qualitygate` suite dominates runtime (~80s), so the full `make test` takes ~90s.
- Running the server (see `README.md`): first `bin/database init <data-dir> --password-file <file>` (or `--password-stdin`; an inline `--password=` is intentionally rejected), then `bin/database serve --data-directory <data-dir> --mysql-listen-address=... --diagnostics-listen-address=...`. A data directory is owned exclusively by one live `serve` process; a second `serve` on the same directory fails with "already in use".
- Diagnostics listener exposes `/live`, `/ready`, and `/metrics`. `serve` emits `database.lifecycle/v1` JSON to stdout and shuts down gracefully on `SIGINT`/`SIGTERM`.
- No `mysql` CLI is installed. Connect with a MySQL client library (the blackbox tests and the server use `caching_sha2_password`; `github.com/go-sql-driver/mysql` works both over plaintext and with `tls=skip-verify`).
