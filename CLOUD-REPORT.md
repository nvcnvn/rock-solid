RUNNING. READY PART 1: commit "node, meta tests: hold what a new leader says about mounts it has not heard from" can land alone. Part 2 (#547) is under way.

## Part 1
- **Finding 2.** `TestStatusSaysWhatWritesWaitForAfterAFailover` (`internal/node/nodes_unheard_test.go`) crashes the control plane's leader after a mount died. While a write waits some 22 s, it reads the leader's facts and `status` twice a second.
- **Finding 3.** The failover test of #508 is in `scripts/seeds.sh` at 40 seeds, booked at 116 s in `scripts/seed-times.tsv` (29 s here on 4 CPUs).
- **Finding 4.** `TestWhatAMountSaidIsNotCountedAsNotHeardFrom` in `internal/meta`; the rules `pg.ready` and `d.Blocks != 0` have a check each in tests that were there.
- **Finding 5.** `capacity.md`, `guarantees.md` and the rule `writes_wait` say when 35 s is no bound; `capacity.md` says what the window of 4,096 does.
- Each of the six rules, taken out one at a time, failed its test (run).

| Check | Result |
| --- | --- |
| `scripts/lint.sh`, MODEL_GATE_BASE at the base | passed, 312 s; `internal/sim/seeds/liveness_test.go` changed after it (one row moved), its package passed |
| `internal/meta`, `internal/ops`, `internal/sim/seeds` whole | passed, 107 s, 1 s, 6 s |
| `internal/node` whole, 227 tests | passed, 311 s |

No note was in the mailbox.
