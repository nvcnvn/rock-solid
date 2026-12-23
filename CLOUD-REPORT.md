# Checks of two cloud branches

Run on 2026-12-23 (UTC) on one cloud machine with 4 CPUs and 15 GB, as root. The own part of each branch is what it adds above `16cd99cff`. Checks ran side by side (at most two heavy packages at once), so the times are longer than each alone. `go test -v -count=1 -timeout 60m` on each package.

## cloud/base-goodbye

Commit checked: `c631ecb744e7547c4e77fd69a31fd76067992a56`.

**PASSED.** Every check asked for passed. The four `neg-bye-*` configurations passing means that each was refused with the violation it expects.

`fault-cost`: on the first table one cell was out of margin, and on the better side: `node-reboot`, `late_s` 2.9 against 3.6 with a margin of 0.6. The script measured that row again over 72 seeds, as its rule says: 3.0, within the margin, so it passed. `stopped_s` was 6.7 (baseline 7.3) and `short_s` 32.1 (33.5). The branch changes no baseline.

Packages (changed by the own part, and every package importing one directly, its tests included; `internal/loop` depends on them only through other tests, and was run too):

`cmd/rock-solid`, `internal/chunkstore`, `internal/chunkstore/storetest`, `internal/core`, `internal/csi`, `internal/disklog`, `internal/driver/tcp`, `internal/frontend/fuse`, `internal/fsclient`, `internal/lease`, `internal/loop/looptest`, `internal/loop/nettest`, `internal/lsm`, `internal/meta`, `internal/node`, `internal/raftshard`, `internal/sim`, `internal/sim/seeds`, `internal/sim/toy`, `tools/fuselayers`, `tools/recalldata`.

| check | result | time | tests passed / skipped / failed |
|---|---|---|---|
| lint | FAIL1 | 27s |  |
| pathcost | ok | 91s |  |
| model-ci-bye-lease | ok | 5s |  |
| model-ci-bye-lock | ok | 6s |  |
| model-ci-bye-txn | ok | 11s |  |
| model-ci-lease-restart | ok | 266s |  |
| model-neg-bye-handoff | ok | 2s |  |
| model-neg-bye-late | ok | 2s |  |
| model-neg-bye-leased | ok | 1s |  |
| model-neg-bye-old-lease | ok | 2s |  |
| internal_loop | ok | 12s | 30 / 1 / 0 |
| internal_chunkstore_storetest | ok | 15s | 9 / 0 / 0 |
| internal_core | ok | 0s | 36 / 0 / 0 |
| internal_csi | ok | 6s | 21 / 0 / 0 |
| internal_node | ok | 623s | 161 / 1 / 0 |
| cmd_rock-solid | ok | 313s | 205 / 15 / 0 |
| internal_disklog | ok | 500s | 395 / 0 / 0 |
| internal_driver_tcp | ok | 6s | 62 / 6 / 0 |
| internal_frontend_fuse | ok | 2s | 45 / 2 / 0 |
| internal_lease | ok | 1s | 24 / 1 / 0 |
| internal_loop_looptest | ok | 50s | 144 / 1 / 0 |
| internal_loop_nettest | ok | 14s | 1 / 0 / 0 |
| lint-again | ok | 491s |  |
| internal_fsclient | ok | 1584s | 717 / 4 / 0 |
| internal_lsm | ok | 1171s | 106 / 0 / 0 |
| internal_raftshard | ok | 81s | 204 / 1 / 0 |
| internal_sim | ok | 55s | 123 / 1 / 0 |
| internal_sim_seeds | ok | 13s | 9 / 0 / 0 |
| internal_sim_toy | ok | 7s | 8 / 0 / 0 |
| tools_fuselayers | ok | 1s | 1 / 0 / 0 |
| tools_recalldata | ok | 1s | 5 / 0 / 0 |
| internal_chunkstore | ok | 2127s | 1094 / 8 / 0 |
| internal_meta | ok | 128s | 713 / 1 / 0 |
| fault-cost | ok | 145s |  |
| fuse-kernel | ok | 396s | 62 / 0 / 0 |

## cloud/base-dsyncone

Commit checked: `54b41e6b77524732f75f33c27884efcdb180a5e6`.

**PASSED.** Every check asked for passed. Its own part changes no model.

One extra run, not asked for, failed because of this machine, and passed once that was worked around:

- `fuse-kernel` stopped at `fuse-review: internal/frontend/fuse skipped a test as root`. The test is new in this branch and skipped 3 of 3 more times (`16cd99cff` does not have it): `call_linux_test.go:17: this process may read no other's call: read /proc/1/syscall: operation not permitted`. Replay: `go test -v -count=1 -run TestTheCallOfAnotherProcessIsReadFromThisKernel ./internal/frontend/fuse`.
- Why: `CallsReadable` tries process 1 as a stand-in for any other. Process 1 here holds `CAP_SYS_RESOURCE` and these runs do not, so the kernel refuses that one file, while `/proc/<pid>/syscall` of an ordinary process reads fine. So the probe says no where the answer is yes. A mount in such a container would log that it cannot tell a program's truncate from the kernel's own, though it could: for the branch's author to judge.
- `fuse-kernel-pidns` is the same script, unchanged, in a PID namespace of its own (`CI=true unshare --pid --fork --mount-proc scripts/fuse-review.sh kernel`), where process 1 is an ordinary one: all passed, none skipped, that test included. `fuse-kernel-cmd` is the script's `cmd/rock-solid` step without the namespace, so with the probe refused: all 17 passed too, `TestALargeDirectAppendUnderALockLandsWhole` and `TestAFailedDirectWriteCutsNothingOfTheOtherNodes` among them.

`fault-cost`: the same as cloud/base-goodbye, number for number on `node-reboot`: first `late_s` 2.9, better than its margin, then 3.0 over 72 seeds, within it.

`uring-dir` is `internal/driver/uring` again with `RS_URING_DIR` set, which runs one test more; `uring-no-ipc-lock` is `TestTheRegistrationFallback` without `CAP_IPC_LOCK`, as it skips for root.

Packages (changed by the own part, and every package importing one directly, its tests included; `internal/loop` depends on them only through other tests, and was run too):

`cmd/rock-solid`, `internal/chunkstore`, `internal/chunkstore/storetest`, `internal/csi`, `internal/disklog`, `internal/driver/tcp`, `internal/driver/uring`, `internal/frontend/fuse`, `internal/fsclient`, `internal/lease`, `internal/loop/looptest`, `internal/loop/nettest`, `internal/lsm`, `internal/meta`, `internal/node`, `internal/ops`, `internal/raftshard`, `internal/sim`, `internal/sim/lincheck`, `internal/sim/toy`, `tools/filehist`, `tools/fuselayers`, `tools/maelstrom`.

| check | result | time | tests passed / skipped / failed |
|---|---|---|---|
| internal_node | ok | 604s | 153 / 1 / 0 |
| cmd_rock-solid | ok | 318s | 206 / 16 / 0 |
| lint | FAIL1 | 21s |  |
| pathcost | ok | 113s |  |
| internal_loop | ok | 15s | 30 / 1 / 0 |
| internal_chunkstore_storetest | ok | 17s | 9 / 0 / 0 |
| internal_csi | ok | 6s | 21 / 0 / 0 |
| lint-again | ok | 263s |  |
| internal_disklog | ok | 810s | 395 / 0 / 0 |
| internal_driver_tcp | ok | 4s | 62 / 6 / 0 |
| internal_driver_uring | ok | 95s | 35 / 8 / 0 |
| internal_frontend_fuse | ok | 1s | 45 / 3 / 0 |
| internal_lease | ok | 1s | 24 / 1 / 0 |
| internal_loop_looptest | ok | 48s | 144 / 1 / 0 |
| internal_loop_nettest | ok | 14s | 1 / 0 / 0 |
| internal_fsclient | ok | 1600s | 735 / 4 / 0 |
| fault-cost | ok | 148s |  |
| internal_lsm | ok | 1271s | 106 / 0 / 0 |
| internal_ops | ok | 2s | 234 / 0 / 0 |
| fuse-kernel | FAIL1 | 9s | 47 / 2 / 0 |
| internal_raftshard | ok | 75s | 204 / 1 / 0 |
| internal_sim | ok | 46s | 123 / 1 / 0 |
| internal_sim_lincheck | ok | 1s | 7 / 0 / 0 |
| internal_sim_toy | ok | 5s | 8 / 0 / 0 |
| tools_filehist | ok | 1s | 6 / 0 / 0 |
| tools_fuselayers | ok | 1s | 1 / 0 / 0 |
| tools_maelstrom | ok | 1s | 3 / 0 / 0 |
| internal_chunkstore | ok | 1607s | 1094 / 8 / 0 |
| fuse-kernel-cmd | ok | 439s | 17 / 0 / 0 |
| internal_meta | ok | 109s | 702 / 1 / 0 |
| fuse-kernel-pidns | ok | 432s | 65 / 0 / 0 |
| uring-dir | ok | 120s | 36 / 7 / 0 |
| uring-no-ipc-lock | ok | 0s | 1 / 0 / 0 |

## What to know about the runs

- `lint` failed at first on both branches, in `scripts/rwx-bench.py --selftest` (`assert p.wait() == 130`), because these runs were started under `nohup`, which makes children ignore SIGHUP, and the test sends SIGHUP. The same selftest exits 1 under `nohup` and 0 with SIGHUP at its default; the script is the same as at `16cd99cff` and on main. `lint-again` is the whole lint with the signal at its default, and is the result that counts.
- `govulncheck` was skipped: its site is blocked here.
- `fuse-kernel` was not asked for: it is `CI=true scripts/fuse-review.sh kernel`, the root tests that mount through the kernel, which plain `go test` skips without `RS_FUSE_DIR`. Kernel here: 6.18.44.
- Run as root: `TestTheRegistrationFallback` (`internal/driver/uring`, cloud/base-dsyncone) skips, as root holds `CAP_IPC_LOCK`. No other test was seen to behave otherwise, and none failed.
- Most checks ran with SIGHUP ignored; only the lint selftest minded.

## Not run

- Tests that skip without a setting of their own: those needing `RS_NETFAULTS` (`internal/driver/tcp`), `RS_ROUND_LATENCY`, `RS_WANT_LOOPS`, `RS_LOADGEN`, `RS_RAW_DEVICE`, `CONFORM_DIR` and the like, and those that skip by their own rule or for a known open issue; the tables count them. `fault-cost` runs `TestFaultCost`, which `internal/node` skips.
- The `deep-*` configurations of `models/sessions`, as asked.
