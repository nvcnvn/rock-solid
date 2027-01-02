#!/bin/bash
# fn-selftest.sh: fn.sh: a raw string's } does not end a function; a method by its type; the uses.
set -uo pipefail
. "$(dirname "$0")/go-testbed.sh"
out=$(dev/fn.sh Sum | head -11); is "a function whole" "internal/a/a.go:5: func Sum(a, b int) int {
// Sum adds,
// twice.
func Sum(a, b int) int {
	const text = \`
}
\`
	return a + b
}

internal/a/a.go:20: func (b *Box) Sum() int { return Sum(b.n, 0) }"
out=$(dev/fn.sh -l Box.Sum internal/a); is "a method's place" "internal/a/a.go:20: func (b *Box) Sum() int { return Sum(b.n, 0) }"
out=$(dev/fn.sh Box); is "a type of a group" "internal/a/a.go:14: Box struct {
	// Box holds one.
	Box struct {
		n int
	}"
out=$(dev/fn.sh -c Sum internal/a/a.go); is "the uses" "internal/a/a.go:26: in far: return Sum(n, n)"
out=$(dev/fn.sh Nope 2>&1) && bad "fn: no such name passes"; has "no such name" 'nothing named Nope'
printf 'package a\n\nfunc tick() string { return "`" }\n\nfunc late() int {\n\treturn 1\n}\n' >internal/a/tick.go
out=$(dev/fn.sh -l late); is "a function below a lone backtick in a string" "internal/a/tick.go:5: func late() int {"
ok
