READY: LAND 090ca5cd7 and dde99defc (restored files lost chunks; main has the bug) and 6de4d36c6 (tests). Rebase over main's 1021183fb first: without it 8 metadata restore tests fail, for a reason that is not #526.

**Branch: cloud/drivetests-c**, on origin/cloud/drivebusy~1 (b810b1c36) as your note asked. cloud/drivetests and cloud/drivetests-b hold earlier states on base-batch1224e-4; drop them.

| Commit | What |
| --- | --- |
| 6de4d36c6 | node tests: the three sweeps' tests. It is 4f7ec24d9 of cloud/ghostseed, taken as it is: land one of the two |
| 090ca5cd7 | meta restore: a store refuses the purger of a metadata group that a restore dropped |
| dde99defc | ctl: a node hears the session table before a placement table that is newer |

## 1. The purge from before a restore: real data loss

**What happens.** An operator deletes files, restores the metadata from an older export, and gets the files back. The machine that led the old metadata was paused, not stopped, and its clocks stood still with it. It resumes, and frees chunks of the files that came back. They read zeros there, with no error, after a restore that said it was done.

**The order (traced at seed 0 of the test):**
1. The old leader's purger has punches out as the machine is paused. The restore runs.
2. It resumes. No clock shows the pause, so it still counts on its lease and sends the punches again. The primaries refuse them, as the placement moved on.
3. It fetches the new placement table and sends them again under the new interval, before it hears the shard map that closes its replica. The primaries order them.

**What was meant to stop it.** The lease: blind here. The interval: overtaken in step 3. The term: compared within one group ID, and a restore gives the group a new one. Sweeps of deleted volumes have had their own check since #392; purges had none.

- **Since when:** read, not run: since restores exist (77a8f601a, 5 December). **Main has it (run at fc7e4c9c6):** of 23 seeds, 16 and 22 lose 3 chunks each after 30 s, 20 after 50 s. #526 only moved the pause in the test's one seed.
- **Who is hit:** a cluster with a storage node in a QEMU guest on kvm-clock, paused (`virsh suspend`, an internal snapshot, a cancelled migration) during a restore, while it purges files the export still holds. A stopped process, a suspend, or a pause the clocks count is safe: 0 of 46 runs each on main.
- **How much:** at most the punches it had out, 3 chunks in each of these runs. It is rare: backup.md has the operator stop every storage node first.

**The fix.** The session table names the lowest live metadata group, and a store refuses purgers of lower ones, or any purger while it holds no table. The new field is appended to the message, which older nodes ignore.

**A second way, rarer.** If the session table and the shard map are lost or 1 s late after the placement table, the paused node can lead a placement group itself and order its own old punch. With both held back: 5 of 36 seeds lose chunks at 1 s, 18 of 36 at 3 s, none at 100 ms. safe-operations.md said that it cannot be a primary; nothing saw to it. Now the leader sends the session table first. By reading, the sweeps had this hole too.

**Why no spec saw it.** models/purge has a purger that keeps to its lease, and no restore. models/voldel had the restore, but only sweeps, and took the second rule for given. voldel has both now: `ci-restore-purge`, `neg-restore-old-purge`, `neg-restore-table-first`.

**After the fix:** 292 runs with a frozen pause from fresh seeds, 0 chunks freed.

## 2. The three sweeps' tests: the product is right

I measured both causes:
- **"131 chunks are left":** node 5's two drives now end their formats in the other order and swap disk IDs 2 and 3. The test cut off the drive that used to be disk 2, so it stopped the wrong groups.
- **28.7 s for 30 s:** the sweeping disk is now on node 5, whose clock runs slow in the simulator (28.85 s for 30 s). The facts count on that clock; the test counted on the run's.

## 3. The 8 metadata restore tests (your note): not #526

**They need main's 1021183fb** ("a metadata restore waits until the new groups' nodes are heard"), which cloud/drivebusy's base lacks.

| Tree | #526 | 1021183fb | Result |
| --- | --- | --- | --- |
| base-batch1224e-4 with my commits | yes | yes | 8 of 8 pass |
| base-batch1225f-4 with #526, drivebusy and my commits (a trial, not pushed; no conflict) | yes | yes | 8 of 8 pass |
| f93871b99~1 | no | no | the one I ran, `TestARestoredCluster...BeforeItsExport`, fails with the same message |
| **this branch** | yes | no | the 2 that finished in 9 minutes fail with that message |

So they fail on this branch until it is rebased over 1021183fb. Nothing to fix.

## 4. Who counts on a new drive being known from the start

A raw drive trims all its segments before it is reported open, so it can be unknown for longer than before. Read, not run; I checked the first three in the code myself, the rest is a helper agent's reading. None loses data. Not fixed, none filed.

1. **A pool can get too few placement groups for good.** `pool` without `-pg-count` counts the disks known at that moment (internal/meta/ctl.go:270, chunkstore/pool.go `PGCountFor`), and running it again keeps the number. Three nodes of 4 raw drives, one drive of each ready: 128 instead of 512. The chart's pool Job passes no count (charts/rock-solid/templates/incluster.yaml:60). The race is older; #526 makes it wider. **I would settle this before #526 lands.**
2. **status is silent about a drive that formats**, however long (internal/ops/rules.go:332). A trim that hangs shows only in `explain node`.
3. **An upgrade takes a node whose drives all still format for a mount daemon** and skips it (cmd/rock-solid/upgrade.go:133).
4. Messages: "no node that holds metadata has joined" (internal/ops/groups.go:90) while its drives format; `maintenance`, `hold` and `refill` say that the record holds no disk of the node.
5. `helm install` waits for the pool Job, so formats of several minutes may pass its timeout.

## Checks

First fresh seed 5704552078. On this branch unless it says otherwise.

| Check | Result |
| --- | --- |
| internal/node, internal/meta, internal/chunkstore whole | pass |
| cmd/rock-solid whole, without RS_FUSE_DIR | passes; `TestFactsWithoutControlPlane` met a port of a test beside it once, and passes 3 of 3 alone |
| internal/fsclient whole (on cloud/drivetests) | one fails, on base-batch1224e-4 too and not on main: `TestALossNotedByNobodyFailsTheMountsRuns`, a plant no seed catches any more |
| `scripts/models.sh ci voldel` (on cloud/drivetests-b, same models/voldel) | all 19 pass, 23 min |
| Conformance, purge traces (on cloud/drivetests-b), seeds 0 to 39 | all 171 traces pass; my time limit ended the script after the last verdict, in its coverage summary |
| The same, 10 fresh seeds; 10 fresh of `TestConformSweepSeeds` | pass, 180 s and 24 s |
| `scripts/lint.sh` | on cloud/drivetests-b passes, 145 s. Here it stops at the base's unused field, internal/chunkstore/client_lists_test.go:56 |
| `scripts/fault-cost.sh` (on cloud/drivetests-b); `pathcost.sh --check` in lint | pass |
| 200 fresh seeds of each of the 26 seeded tests of internal/node | 5,199 of 5,200 pass, 101 min; swarm seed 5704552178 fails, on main too (below) |

**The swarm seed:** main fails it too, with the same symptom (a read held 9 s is answered short). It is the bug the review of evictlive met at seed 93524631663. The bases b810b1c36 and 916ebc343 pass this seed, as another order of events misses it there. I did not look for its cause.

    go test ./internal/node -run '^TestTheSwarmRunKeepsItsInvariants$' -seed 5704552178 -seeds.first=5704552078

## Not checked, and left

- **The same blind lease with no restore:** a leader paused with frozen clocks may resend a punch after its group elected another leader, to a primary that restarted since and saw no newer term. Read, not run; it is the open question on stops no clock shows (roadmap.md), which reaches further than purges.
- No real QEMU guest: the pause is the simulator's.
- An older control plane or node beside a new one is covered by the wire tests alone.
- Epoch traces beyond the scripted run named above: no epoch rule changed.

Mailbox: one note, of 01:55; both points are done. Nothing newer at the end.
