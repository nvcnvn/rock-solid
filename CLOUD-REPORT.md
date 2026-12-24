# Cloud lane report: #498, a disk a group left is remembered until its successor has recovered

Branch `cloud/formerdisk`, one commit on `cloud/base-modelgaps2` (0060fc415). Drop this file before landing.

## What was done

- **Spec** (`models/epoch/epoch.tla`): `Started` starts an interval for every action that does (marks, moves, removals,
  splits, give-ups) and keeps each disk the table names until that interval or a later one recovers. `Forgotten`, the excuse
  for #498, now covers a disk only when the table that forgot it did so on a recovery. `neg-former-late-report` takes the
  rule out and breaks `PrimarySource`.
- **Code** (`placement.go`): a new interval's `Left` takes the disks of the past intervals too (`leftBehind`). Plant:
  `forgetAtLateReport`.
- **Tests** (`former_late_test.go`): the issue's order through the leader's own `Next`, with the late report at four points.
  Before the fix the acknowledged write reads as unfound at each. A second test checks what ends a name.
- **Conformance**: the four runs leave traces; each passes, and each planted one is rejected. `tools/tracedata` now puts an
  activated report after the interval that starts in the same table.
- **Docs**: the rule, why, and what was rejected in `epochs.md` (Sources); one paragraph in the operator's page on disks.

## Decisions, and what to look at first

1. **A table that takes the late report together with the ask keeps the disk too.** The issue does not name this case. Both
   can reach the leader before its next table. The code reads the past intervals of the table before.
2. **The excuse is narrowed, not gone.** Both reports before the first loss cannot be saved. Nor can a loss the leader has not
   heard of when it takes the last report: the spec excuses that too.
3. **What ends a name:** a recovery without the disk, or the pool's deletion. Tested for a dead disk, a split and a give-up. A
   PG that cannot recover keeps the name until an operator gives it up.
4. **Size and encoding:** the encoding is unchanged. A disk is listed once, and only if it was a member since the last recovery.
   Restarts add nothing; there is no fixed cap, so a PG that never recovers gains 4 bytes for each new member it goes through.
5. **Wiping a named disk:** `disk remove` is refused while a PG names it. `disk lost` is not, if it is no member. A disk wiped
   by hand comes back under a new ID, and a write only it held is unfound.
6. **Open: `status` and `explain disk` do not show such a disk.** `explain disk` lists only the PGs it is a member of, so it can
   look free. Only the refusal of `disk remove` tells, and the operator's page now says so. Showing it is a change of its own.
7. **Three older tests changed**, all in `former_lost_test.go`. They took both reports in the table that starts the next
   interval and expected the disk forgotten. One now expects the name kept; two have the reports arrive in time.

## Checks

On the final code. Only a row of `model-times.tsv` changed after them. The machine ran several at once, so most times are high.

| Check | Result | Time |
| --- | --- | --- |
| `scripts/lint.sh`, `MODEL_GATE_BASE=7d0285cb1` | pass, govulncheck skipped | 2 min |
| `ci-former-lost` | pass, 892,756 states, as in the issue | 391 s, 4 workers |
| `neg-former-late-report` | breaks `PrimarySource` | 123 s, 4 workers |
| `ci-former-source` / `-left` / `-stale` | pass, 174,458 / 189,650 / 20,916 states | 276 / 296 / 31 s |
| `ci-unfound-disproved`, `ci-giveup-left` | pass, 31,390 / 39,201 states | 67 / 30 s |
| `ci-split`, `ci-split-none`, `ci-giveup-stopped` (actions rewritten, rule not in play) | pass, 271,968 / 78,293 / 856,165 states | 627 / 200 / 1,271 s |
| The 8 other negatives whose plans have former disks | each breaks as it says | 7 to 67 s |
| `internal/chunkstore`, whole | pass | 49 min |
| `internal/node`, whole | pass | 9 min |
| `internal/meta`, `cmd/rock-solid`, `internal/fsclient`, whole | pass | 2, 7, 23 min |
| `internal/ops`, `csi`, `frontend/fuse`, `lease`, `loop`, `trace`, `driver/uring`, `chunkstore/storetest`, `tools` | pass | 2 min |
| `scripts/fault-cost.sh` | pass | 6 min |
| `scripts/pathcost.sh --check epoch` | pass | 9 s |
| `scripts/conform.sh`, epoch: scripted, sweep seeds, seeds 0 to 9 | 62 traces pass | 27 min |
| `scripts/conform.sh plants`: `forgetAtLateReport`, `oldReport`, `removeOnActivation` | each caught | 25 min |
| `scripts/seeds.sh`, every chunkstore test at its own count | pass | 3 h |

- In fault-cost, `node-reboot` was out of margin on the short table and within it over 72 seeds.
- `seeds.sh` picks tests by name, so it also ran `TestMetamorphic` of `internal/lsm`. That one hit its 30-minute limit on the
  loaded machine, with no seed failed. This change does not touch the package.
- The first whole run of `internal/chunkstore` failed in one of the three older tests; the row above is the run after its fix.
- The first `seeds.sh` run was stopped at this machine's limit of two hours; two more covered the rest of the list.

## Not checked

- The other `ci` and negative configurations of `models/epoch`: their plans have no former disks, so the rule does not act there.
- The deep configurations, `deep-former-lost` and `deep-former-faults` among them.
- `ci-former-lost` with one table more, which the issue ran to depth 35.
- A cluster of mixed releases. A leader on an older release keeps the old rule until it is upgraded; the tables read the same.
