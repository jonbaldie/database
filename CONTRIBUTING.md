# Contributing

Thank you for improving database. We welcome documentation, tests, bug fixes,
and feature contributions through ordinary GitHub pull requests.

## Before opening a pull request

- Follow the repository's `AGENTS.md` and the domain language in `GLOSSARY.md`.
- Keep each pull request focused and explain its behaviour and verification.
- Run the relevant checks locally. `make quality` is the project quality gate.
- A prior issue is welcome when it helps discussion, but it is not required.

Pull requests need passing project checks and maintainer approval before merge.
The project is maintainer-led; see [GOVERNANCE.md](GOVERNANCE.md).

## Local resource limits

Heavy local Go verification can load a machine. Leave capacity for your other
work. For the quality gate and mutation tests, limit Go to two runtime
processors and two concurrent package jobs:

```sh
GOMAXPROCS=2 GOFLAGS='-p=2' make quality
GOMAXPROCS=2 GOFLAGS='-p=2' make mutation-lines
```

Use `make mutation-lines` for production Go changes. Use `make mutation` when
changing `Makefile`, `go.mod`, `go.sum`, `.github/workflows/ci.yml`,
`scripts/ci/`, `scripts/mutation-threshold.sh`,
`scripts/test-mutation-threshold.sh`, or `testdata/mutation-threshold/`.

Run only one fuzz campaign at a time. A campaign needs one package, one fuzz
target, and a time limit. Use 30 seconds. For example:

```sh
GOMAXPROCS=2 GOFLAGS='-p=2' go test ./internal/storage -run '^$' -fuzz '^FuzzWALPayloadRoundTrip$' -fuzztime=30s
```

`go test ./...` and `make test` run fuzz seed inputs as ordinary tests. They do
not start fuzz campaigns. Do not call these ordinary test runs fuzz campaigns.

## Contribution terms

By intentionally submitting a contribution for inclusion, you agree that it is
provided under the [Apache License 2.0](LICENSE). The project does not require a
Contributor License Agreement or Developer Certificate of Origin sign-off.

Do not commit local tooling state or metadata, including `.beads/`.

## Coding standards.

Please read [CODING_STANDARDS.md](CODING_STANDARDS.md), understand it, and use
it whenever working with production code. 
