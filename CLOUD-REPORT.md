READY: two commits on cloud/base-batch1225m. The first (e41127936, part 1) can land alone; the second (64eded2ca) fixes #541.

Branches: cloud/wake541-c is this state. cloud/wake541 holds part 1 alone. cloud/wake541-b holds an earlier wording of the second commit (same code) and the probe, `internal/node/zz_wake541_probe_test.go`, which is not to land.

# The cause

A storage machine paused through a metadata restore, with clocks that stood still, goes on as before for the second until it hears of the restore. Its old purger sends its punches, and its disks that lead a placement group order them. While the node with the chunk's other copy is away, the group peers without it and completes such a punch, and the good copy is replaced when that node returns. The restored file reads zeros. The design and models/voldel took it for given that peering drops these punches; it does so only if a member that lacks the punch answers.

# The fix

Before a disk answers peering, it drops the punches it ordered itself in this run, has not committed, and whose purger or sweeper its session table has ended since (`Store.DropEnded`, internal/chunkstore/store_peer.go, called in `answerPeers`). Nobody can have been answered for them. To the others it looks like a disk that lost the record in a crash. An ordinary purge has no message, wait or round trip more.

- This is the review's suggestion, but for one thing: the disk that ordered the punch drops it as it answers, whichever disk leads the new interval. With two of three copies on paused machines the second copy then goes back to the chunk's bytes too.
- The sweeper's punch was open to the same. TLC shows it (`neg-restore-old-sweep`), and the same rule closes it.
- Not taken: a round trip to the control plane before each punch is ordered (it would hold ordinary purges); members that refuse the punch (the primary alone logs and completes it).

# The model

A disk that stood still now orders punches, which wait for the group's next peering (`Decide`). Without the rule TLC loses a restored chunk, by a purger and by a sweeper. New: `neg-restore-old-interval`, `neg-restore-old-sweep`, `ci-restore-old`. `ci-restore-faults` leaves these punches out for its budget; `ci-restore-old` has them under the same faults on one chunk. `ci-restore` has 30.3 M states now, so its row in scripts/model-times.tsv went from 181 to 540: an estimate, this machine's 1,042 s scaled by what ci-restore-faults took here (763 s) against its row (401).

# What is left open, and in the design

- The primary that logged such a punch restarts within that second while the other copy is still away: it no longer knows that nobody was answered. Run in TLC: with two nodes down instead of one, `ci-restore-purge` loses a chunk.
- A placement group whose other copies were already marked down when its last node stood still. Read, not run.
- Three copies with min_live 1, where the primary goes away and another paused machine holds the punch. Read, not run.

# Findings beside it

- On the base too: the invariant "a purger's punch leaves a device only under its term's lease" fails in 5 of 2,900 probe runs with a frozen pause. No chunk was freed in any of them. Seed 541100032 replayed on the untouched base, the other four with the new rule planted off. Replay, with the probe file in internal/node: `ZN=1 ZSTAND=2 ZFIRST=541100032 go test ./internal/node -run TestZZOldInterval -v`; also 541100393 and 541100734, and `ZN=1 ZFIRST=364508483` or `364508518` with `-run TestZZPurgeStanding`. I did not look for its cause.
- Read only: a woken primary can order a write of a fenced client's session in the same second, and peering can complete it. That is a write the application had sent, not a freed chunk, so I left it as it is.

# Checks

| Check | Result |
| --- | --- |
| The review's four replays (165087104 and 165087083; 69249081 and 69249425 with two nodes standing) | nothing freed; the punches are still ordered after the wake |
| Its probe, two nodes standing and one away, 1,000 runs each from 541100000 and 541200000 (the latter with ZLAG=0) | no chunk freed; 3,571 punches ordered after the wake. 16 runs ended in the probe's own set-up ("no punch"), 3 in the lease invariant above. With the rule planted off, the second thousand loses chunks in 1 run |
| One node standing among five, one or two others away longer, 600 runs from 5410000 | no chunk freed; only 15 runs ordered a punch after the wake, and 4 ended in set-up. With the rule planted off, 5 of the same 600 lose a chunk |
| The review's probes of purges and sweeps through a restore, 300 runs each from 364508410 | no chunk freed; 1 run ended in set-up, 2 in the lease invariant |
| `TestAPunchOrderedBeforeItsNodeHeardOfARestoreFreesNothing`: purger and sweeper, 2 and 3 copies, planted and not, past restarts and with every node back | pass; it fails with the drop not pinned for a restart |
| `scripts/models.sh ci voldel` | all pass: ci-copylate 398 s, ci-restore 1,042 s, ci-restore-faults 763 s, ci-restore-old 56 s, ci-restore-purge 168 s, ci-sweep and every negative (4 workers, the machine shared) |
| `scripts/lint.sh`, MODEL_GATE_BASE at the base, on 64eded2ca | pass |
| Whole packages: chunkstore 1,718 s, node 673 s, meta 139 s, fsclient 1,258 s, cmd/rock-solid 343 s, ops, driver/tcp, driver/uring, storetest, frontend/fuse, loop | pass (without RS_FUSE_DIR, so the tests that mount skip; the one part 1 changes ran on a real mount, pass in 38 s) |
| `scripts/seeds.sh`, first seed 364508410, 2,800 seeds of 15 tests in 1,770 s | pass |
| Conformance, the epoch and purge traces: seeds 0 to 39 (261 traces), 10 fresh from 208394 | pass. voldel has no traces |
| `scripts/pathcost.sh --check voldel purge epoch`, `scripts/fault-cost.sh` | pass |

The package, seed and probe runs were on the same Go code as 64eded2ca; after them only scripts/model-times.tsv and the commit message changed.

Not checked: a real guest paused by QEMU; the conformance plants; a mixed-version cluster; the fix with volume sweeps in the one-node variant. The step is not in models/epoch: I read that it equals that model's crash of a primary that loses its own record, and did not run it there.

No note was in the mailbox (looked before part 1, during the checks and before this report).
