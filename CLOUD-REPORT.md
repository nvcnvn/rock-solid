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

Still running; the second commit has it.

## What to know about the runs

- `lint` failed at first on both branches, in `scripts/rwx-bench.py --selftest` (`assert p.wait() == 130`), because these runs were started under `nohup`, which makes children ignore SIGHUP, and the test sends SIGHUP. The same selftest exits 1 under `nohup` and 0 with SIGHUP at its default; the script is the same as at `16cd99cff` and on main. `lint-again` is the whole lint with the signal at its default, and is the result that counts.
- `govulncheck` was skipped: its site is blocked here.
- `fuse-kernel` was not asked for: it is `CI=true scripts/fuse-review.sh kernel`, the root tests that mount through the kernel, which plain `go test` skips without `RS_FUSE_DIR`. Kernel here: 6.18.44.
- No test failed or was skipped for being run as root.

## Not run

- Tests that skip without a setting of their own: those needing `RS_NETFAULTS` (`internal/driver/tcp`), `RS_ROUND_LATENCY`, `RS_WANT_LOOPS`, `RS_LOADGEN`, `CONFORM_DIR` and the like, and those that skip by their own rule or for a known open issue; the tables count them. `fault-cost` runs `TestFaultCost`, which `internal/node` skips.
- The `deep-*` configurations of `models/sessions`, as asked.
