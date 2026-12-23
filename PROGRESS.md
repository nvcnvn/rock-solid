# checks-j: interim results

- Check 1, `scripts/lint.sh` with `MODEL_GATE_BASE=7d0285cb1`: PASSED, 195 s (govulncheck skipped).
- Check 2: nine of 17 configurations passed (`ci-former-lost` 892,786 states, 957 s with two workers); eight short ones to come.
- Check 3: every importing package passed (`internal/chunkstore` 1,172 s, `internal/fsclient` 1,488 s beside TLC); `internal/node` to come.
- Check 4: not started.
- Finding, run: the tests' `next()` takes a recovered report of an interval a member asked to end. The leader and the spec refuse it, so
  three of the new Go tests assert a table the leader never makes (`former_lost_review_test.go`).
- `PrimarySource`'s new excuse alone lets through 40 of 917,623 states, all of one order: the activated report after both losses.
