#!/bin/sh
set -eu

export GOMAXPROCS=2 GOFLAGS=-p=2
executable="$PWD/bin/database"
"$executable" version --format=json
shasum -a 256 "$executable"
DATABASE_BLACKBOX_EXECUTABLE="$executable" go test -count=1 -v ./test/blackbox \
    -run '^(TestExecutableVersionAndLifecycleArePublic|TestDiagnosticsHTTPContractIsObservableEndToEnd|TestMySQLClientCanAuthenticatePersistAndResetSession)$'

make validate-query-explanation
.agents/skills/verify-wal-atomicity/run
make quality
