#!/bin/sh
set -eu
image="$1"
docker run --rm --cpus 2 -e GOMAXPROCS=2 -e GOFLAGS=-p=2 "$image" sh -ec '
test "$(id -u)" != 0 && test -w /workspace && test ! -e /workspace/.git || exit 1
for tool in go git curl shasum java npm npx bash ps python3 gcc make; do command -v "$tool"; done
go version
go mod verify
test "$(go env GOTOOLCHAIN)" = local
test -f .github/workflows/ci.yml
test -w "$(go env GOPATH)/bin"
test -w /home/dev
test -f "$TLA2TOOLS"
shasum -a 256 "$TLA2TOOLS" bin/database
bin/database version --format=json
make validate-query-explanation
.agents/skills/verify-wal-atomicity/run
DATABASE_BLACKBOX_EXECUTABLE="$PWD/bin/database" go test -race -count=1 -v ./test/blackbox -run "^(TestExecutableVersionAndLifecycleArePublic|TestDiagnosticsHTTPContractIsObservableEndToEnd|TestMySQLClientCanAuthenticatePersistAndResetSession)$"
'
