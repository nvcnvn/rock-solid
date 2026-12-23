# Cloud checks C: base-flushfail

Checked on 2026-12-23 on one cloud machine: 4 CPUs, 15 GB, Linux, as root. Checks run side by side, so times are longer
than alone.

## cloud/base-flushfail at dfda5f3ae13cf147ba5b96252d53ac546385cfe9: FAILED, one lint finding; every test passed

Its own part is the ten commits above 8d91c2418.

| Check | Result | Time |
|---|---|---|
| `scripts/lint.sh`, `MODEL_GATE_BASE=8d91c2418` | **failed** in staticcheck, below | 735 s |
| `scripts/fault-cost.sh` | passed, no row costs more | 177 s |
| `scripts/pathcost.sh --check compare epoch purge recall sessions voldel voters` | passed, no path costs more | 136 s |
| `scripts/models.sh ci checkpoint` | passed: `ci`, and 4 negatives each violating what it names | 79 s |
| `SEEDS=300 scripts/seeds.sh TestMetaReplicasOnADiskThatFillsRecover TestMetaReplicasOnADeviceCheckpointCompactAndRecover` | passed, 600 seeds | 307 s |
| `SEEDS_RANGE=1 SEEDS=300 scripts/seeds.sh TestMetaReplicasOnADiskThatFillsRecover` | passed, 300 seeds (300 to 599) | 61 s |
| `go test` of 20 packages, below | passed | |
| `CI=true scripts/fuse-review.sh kernel`, not asked for | passed, 91 tests, none skipped | 391 s |

### The lint failure

    internal/loop/looptest/meta_late_test.go:24:2: this value of rep is never used (SA4006)

- It fails every time: 3 of 3 at the tip, staticcheck alone. The base passes 3 of 3; it does not have this file.
- Replay: `staticcheck ./internal/loop/looptest` with the version `scripts/lint.sh` pins, v0.8.2.
- It is the only finding of `staticcheck ./...`. Every step before it passed. Of the two after it, which lint did not
  reach, the license check passes run alone and govulncheck cannot run here.
- Lint is slow rather than stuck: `scripts/gate-branch-test.sh` alone took 504 s of it.

### Costs

- `scripts/fault-cost.sh` found `node-reboot` out of margin at first and in margin over 72 seeds, which decides:
  stopped 6.7 s (baseline 7.3), late 3.0 s (3.6), short 32.1 s (33.5). So the base was not measured.
- `scripts/pathcost.sh --check` alone prints its usage and exits 2: it needs models. These are all that have a path; the
  `checkpoint` model has none.

### Packages

The ten commits change `internal/chunkstore`, `internal/disklog`, `internal/loop`, `internal/loop/looptest`,
`internal/meta` and `internal/raftshard`. The other 14 import one of them directly, tests included (`go list`).
Each ran whole with `go test -v -count=1 -timeout 60m`, at most two heavy ones at once. Counts include subtests.

| Package | Result | Time | Passed, failed, skipped |
|---|---|---|---|
| `cmd/rock-solid` | passed | 301 s | 215, 0, 15 |
| `internal/chunkstore` | passed | 1,912 s | 1529, 0, 8 |
| `internal/chunkstore/storetest` | passed | 13 s | 80, 0, 0 |
| `internal/csi` | passed | 4 s | 21, 0, 0 |
| `internal/disklog` | passed | 460 s | 810, 0, 0 |
| `internal/driver/tcp` | passed | 4 s | 115, 0, 8 |
| `internal/driver/uring` | passed | 87 s | 76, 0, 13 |
| `internal/frontend/fuse` | passed | 1 s | 47, 0, 2 |
| `internal/fsclient` | passed | 1,567 s | 960, 0, 4 |
| `internal/loop` | passed | 16 s | 41, 0, 1 |
| `internal/loop/looptest` | passed | 74 s | 223, 0, 1 |
| `internal/loop/nettest` | passed | 16 s | 201, 0, 0 |
| `internal/lsm` | passed | 783 s | 149, 0, 0 |
| `internal/meta` | passed | 178 s | 1118, 0, 1 |
| `internal/node` | passed | 589 s | 219, 0, 1 |
| `internal/ops` | passed | 3 s | 255, 0, 0 |
| `internal/raftshard` | passed | 82 s | 243, 0, 1 |
| `internal/sim/metamorphic` | passed | 1 s | 15, 0, 0 |
| `tools/maelstrom` | passed | 1 s | 3, 0, 0 |
| `tools/recalldata` | passed | 1 s | 5, 0, 0 |

As root, `TestTheRegistrationFallback` of `internal/driver/uring` skips, since root may lock any amount of memory. No
other test was seen to behave otherwise as root.

## Not run

- govulncheck: its site is blocked here.
- Skipped tests that no other check here ran: five of `internal/chunkstore` that need `ROCKSOLID_LONG_SIM`; those that
  write traces for `scripts/conform.sh` (`internal/chunkstore`, `internal/fsclient`, `internal/meta`,
  `internal/raftshard`); `internal/driver/tcp`'s under network faults and its load generator's;
  `internal/driver/uring`'s on a raw device or a drive to measure; one each of `internal/loop` and
  `internal/loop/looptest` that need a container with a CPU limit.
- Four more skip for a known limit or owed work: `TestAVersionWholeOnAFormerDiskAloneGivesWayToAMembersLaterOne`
  (`internal/chunkstore`), and of `internal/fsclient` `TestALookupOfAFileAnotherProcessKeepsReadingOrWritingAnswers`,
  `TestAReadAfterAWriteWhosePageLeftTheCacheReturnsItBesideALaterWrite` and
  `TestAnOpenAcrossTwoRenamesOverItsNameOpensTheFile`.
- The kernel-mount tests that `cmd/rock-solid` and `internal/frontend/fuse` skip ran under `scripts/fuse-review.sh`.
- `checkpoint/deep.cfg`, as asked.
