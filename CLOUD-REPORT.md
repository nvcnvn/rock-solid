# Cloud checks A: base-truncreg, base-staleattr

Checked on 2026-12-23 on one cloud machine: 4 CPUs, 15 GB, Linux, as root. The base is 16cd99cff. Checks ran side by
side, at most two heavy packages at once, so the times are longer than alone. Tests ran with
`go test -v -count=1 -timeout 60m`, lint with `MODEL_GATE_BASE=16cd99cff`.

## cloud/base-truncreg: PASSED at ed52e3cbd20ea64ccc3c47c7edf236f5c6f033d3

Its own part changes `internal/fsclient`; `cmd/rock-solid`, `internal/frontend/fuse` and `internal/node` import it.

| Check | Result | Time | Tests passed, failed, skipped |
|---|---|---|---|
| `scripts/lint.sh` | passed, govulncheck skipped (its site is blocked) | 117 s | |
| `internal/fsclient` | passed | 1,513 s | 718, 0, 4 |
| `internal/node` | passed | 623 s | 153, 0, 1 |
| `cmd/rock-solid` | passed | 335 s | 205, 0, 15 |
| `internal/frontend/fuse` | passed | 1 s | 44, 0, 2 |

Skipped:
- 13 tests of `cmd/rock-solid` and 2 of `internal/frontend/fuse` mount through the kernel and need `RS_FUSE_DIR`. They are
  queued apart, through `scripts/fuse-review.sh kernel`; the result comes with the second commit.
- `TestCtlProcess` and `TestNodeProcess` are helper processes of other tests; `TestFaultCost` and
  `TestPurgeTruncatePlantsKeepTraces` run only under their scripts.
- Three of `internal/fsclient` skip for a known limit or owed work:
  `TestALookupOfAFileAnotherProcessKeepsReadingOrWritingAnswers`,
  `TestAReadAfterAWriteWhosePageLeftTheCacheReturnsItBesideALaterWrite`,
  `TestAnOpenAcrossTwoRenamesOverItsNameOpensTheFile`.

## cloud/base-staleattr: running at eaabfa9049d68cc49db0bbdc9b67d801d0988ba1
