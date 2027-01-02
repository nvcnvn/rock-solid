#!/bin/bash
# testsum-selftest.sh: testsum.sh: the counts as ever, then what failed.
set -uo pipefail
. "$(dirname "$0")/go-testbed.sh"
sed -i.bak 's/return a + b$/return a - b/' internal/a/a.go
for v in '' -v; do
	go test $v ./internal/a >"$T/red$v.log" 2>&1
	out=$(dev/testsum.sh "$T/red$v.log" | sed -n '/^failed/,$p')
	is "what failed $v" "failed: TestSum (internal/a)
    a_test.go:7: a step
    a_test.go:10: got -1
    replay: go test ./internal/a -run '^TestSum$' -seed 7"
done
sed 's/return a + b$/panic("gone")/; ' internal/a/a.go.bak >internal/a/a.go
go test ./internal/a >"$T/panic.log" 2>&1
out=$(dev/testsum.sh "$T/panic.log"); has "counts first" '^packages: 0 ok, 1 failed'; has "the panic" '^    panic: gone .*at internal/a/a\.go:9$'
has "a replay made up" "^    replay: go test -count=1 -run '\^TestSum\\$' \./internal/a$"
mv internal/a/a.go.bak internal/a/a.go
go test ./internal/a >"$T/green.log" 2>&1
out=$(dev/testsum.sh "$T/green.log") || bad "testsum warns of a green log"
is "a green log" "packages: 1 ok, 0 failed, 0 no test files"
ok
