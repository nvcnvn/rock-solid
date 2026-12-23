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
- 13 tests of `cmd/rock-solid` and 2 of `internal/frontend/fuse` mount through the kernel and need `RS_FUSE_DIR`. They
  ran apart, all passing: `CI=true scripts/fuse-review.sh kernel`, 61 tests passed and none skipped, 392 s.
- `TestCtlProcess` and `TestNodeProcess` are helper processes of other tests; `TestFaultCost` and
  `TestPurgeTruncatePlantsKeepTraces` run only under their scripts.
- Three of `internal/fsclient` skip for a known limit or owed work:
  `TestALookupOfAFileAnotherProcessKeepsReadingOrWritingAnswers`,
  `TestAReadAfterAWriteWhosePageLeftTheCacheReturnsItBesideALaterWrite`,
  `TestAnOpenAcrossTwoRenamesOverItsNameOpensTheFile`.

## cloud/base-staleattr: PASSED at eaabfa9049d68cc49db0bbdc9b67d801d0988ba1

Its own part, which holds base-truncreg's, changes `internal/fsclient`, `internal/sim`, `internal/trace` and
`tools/recalldata`; 25 packages import one of them directly, tests included.

| Check | Result | Time | Tests passed, failed, skipped |
|---|---|---|---|
| `scripts/lint.sh` | passed, govulncheck skipped (its site is blocked) | 163 s | |
| `internal/fsclient` | passed | 1,250 s | 727, 0, 4 |
| `internal/node` | passed | 564 s | 153, 0, 1 |
| `internal/chunkstore` | passed | 1,188 s | 1094, 0, 8 |
| `cmd/rock-solid` | passed | 308 s | 205, 0, 15 |
| `internal/frontend/fuse` | passed | 1 s | 44, 0, 2 |
| the 24 other packages, below | passed | 1,431 s | 2,182, 0, 20 |
| `scripts/fuse-review.sh kernel`, `CI=true` | passed | 399 s | 61, 0, 0 |
| `scripts/conform.sh plants recall` | passed, every plant caught | 37 s | |
| `scripts/fault-cost.sh` | passed | 129 s | |
| `scripts/pathcost.sh --check recall` | passed | 5 s | |
| `scripts/pathcost.sh --check compare epoch purge sessions voldel voters` | passed | 92 s | |

- The 24 other packages: `internal/chunkstore/storetest`, `internal/disklog`, `internal/driver/tcp`,
  `internal/driver/uring`, `internal/lease`, `internal/loop`, `internal/loop/looptest`, `internal/loop/nettest`,
  `internal/lsm`, `internal/meta`, `internal/ops`, `internal/raftshard`, `internal/sim`, `internal/sim/lincheck`,
  `internal/sim/toy`, `internal/trace`, and of `tools/`: `filehist`, `fuselayers`, `leasedata` (has no tests),
  `maelstrom`, `purgedata`, `recalldata`, `tracedata`, `votersdata`.
- `scripts/pathcost.sh --check` alone prints its usage and exits 2: it needs a model. The branch touches `recall`.
- `scripts/fault-cost.sh` found `node-reboot` out of margin at first and in margin over 72 seeds, which decides.
- `internal/fsclient`, `internal/node`, `cmd/rock-solid` and `internal/frontend/fuse` skip what they skip on
  base-truncreg.

## Not run

- govulncheck.
- Tests that need what this machine was not given: `internal/driver/tcp`'s five under network faults
  (`scripts/net-faults.sh`) and its load generator's; `internal/driver/uring`'s on a raw device or a drive to measure
  (`RS_RAW_DEVICE`, `RS_URING_DIR`); `internal/loop`'s two in a container with a CPU limit.
- As root, `TestTheRegistrationFallback` of `internal/driver/uring` skips, since root may lock any amount of memory. No
  other test was seen to behave otherwise as root.

## Discarded runs

The first start of base-truncreg's lint, `internal/fsclient` and `internal/node` was stopped after under two minutes and
begun again: the launcher used `nohup`, so programs ignored SIGHUP, and `scripts/rwx-bench.py --selftest`, which sends
it, failed. With default signals it passes. No check of either branch failed otherwise.
