# Checks of slowpeer-2 and a45a0a660

- **`origin/cloud/base-slowpeer-2`, ca2648577 (#490): FAILED**, by `scripts/lint.sh` alone: a new seeded test has no row in `scripts/seed-times.tsv`.
  Every test asked for passed.
- **a45a0a660 (#466): PASSED.**

No planted bug went uncaught on either, so no plant failure is listed.

| Commit | Check | Result | Time | Counts |
|---|---|---|---|---|
| ca2648577 | `go test -count=1 -timeout 60m ./internal/fsclient` | passed | 1,133 s | 719 passed, 0 failed, 4 skipped |
| ca2648577 | `CI=true scripts/fuse-review.sh kernel` | passed | 398 s | 61 passed, 0 failed, 0 skipped |
| ca2648577 | `scripts/lint.sh`, base a45a0a660 | **failed**, exit 1 | 12 s | stopped at the seed-times check |
| ca2648577 and a stand-in row | the same, to see what the stop hid | passed | 519 s | every later check; govulncheck skipped |
| a45a0a660 | `go test -count=1 -timeout 60m ./internal/fsclient` | passed | 1,160 s | 719 passed, 0 failed, 4 skipped |
| a45a0a660 | `scripts/lint.sh`, base 8d91c2418 | passed | 248 s | govulncheck skipped |

4 CPUs, 15 GB, root. The two fsclient runs ran side by side with a lint beside them, so the times are high. Both were run with `-v`, for the counts.
The four skips are the same on both and are written in the tests: three wait for later work or a kernel fix, one runs only under `scripts/conform.sh`.

## Failure: lint on ca2648577

`MODEL_GATE_BASE=a45a0a660 scripts/lint.sh` prints:

    seeded tests with no row in scripts/seed-times.tsv: [...]
      internal/chunkstore TestPeeringOnASlowNodeEndsAfterARestart

The branch adds the test to `scripts/seeds.sh` (40 seeds) and not to `scripts/seed-times.tsv`. It is no fault of the code. With a row of 100 s added in
a scratch worktree, not pushed, every later check of lint passed.
