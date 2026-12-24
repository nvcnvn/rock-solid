# Triage of #489, #455, #442, #441, #423, #411, #389 and fsclient seed 102

Nothing here loses acknowledged data and no two nodes ever serve one placement group. One report is a fault a user can meet: the audit command says so when it is not true. The other nine causes are in our tests or the simulator. All are fixed on this branch, but #411, which main had cured. The branch starts at 09947567; main has gone on since, and merging it (seen at 03:00 UTC) has one conflict: main moved the voters' code out of internal/node/nodes_run_test.go to internal/node/nodes_voter_test.go, so the `grantor` field of voterRep and the line of `config` that sets it (34c66461) go there. Nothing here was run on the newer main.

"Own commit" is the issue's seed at the issue's commit, "main" the same seed at 09947567.

| Issue | Test | Own commit | Main | Class | Cured by |
| --- | --- | --- | --- | --- | --- |
| #455, seeds 163354059996, 322130326426 | TestAuditorQuietOnAHaltedReplica | fail | fail | **product: false alarm of `rock-solid audit` and `status`** | 12d6a911 |
| #455, seed 322205095952 | the same | fails | fails | false alarm of the test | 34c66461 |
| #489 | TestMountsWriteBackUnderTheLeadersGrants | fails | fails | false alarm of the test (looked like a hang) | 2d672874 |
| none | TestAMountsHistoriesKeepTheirInvariantsWritingBack, seed 102 | - | fails | false alarm of the test (looked like a hang) | 0e8c4ea9 |
| #442 | TestAnOrphanIsNeverFreedWhileALiveSessionHasItOpen | fails | fails | fault of the simulator | 2803814e |
| #423 | TestTheMountsRunKeepsItsInvariantsMovingDirectoriesAcrossEachOther | fails | passes, only moved by 63296b1e | false alarm of the test (looked like lost data) | e19b479d and e99f84e1 |
| #441, seeds 85935678003, 85902879483, 85902879614, and 85900375799 | TestStatusTellsTheTruthAcrossFaults | fail | fail | two false alarms of the test | 44318ec7 |
| #389 | TestPurgersOnStorageNodesFreeUnlinkedAndTruncatedFiles | fails | passes, only moved by 88089bf4 | false alarm of the test | 48fd0f1d |
| #411 | TestNoSessionIsFencedWhileItsClientsLeaseRuns | fails | passes | fault of the test, cured on main | 3ddde589 (close it) |

Fresh seeds, from the issue's first on: on main (09947567) and on this branch.

| Test | Main: seeds run, failing | Branch: seeds run, failing |
| --- | --- | --- |
| #455 TestAuditorQuietOnAHaltedReplica | 2,000: 322205095952 | 1,000: none |
| #489 TestMountsWriteBackUnderTheLeadersGrants | not run (its own triage: 40, none); about 20 s a seed | 450 of the 1,000: none |
| seed 102, TestAMountsHistories...WritingBack | 500 of the 2,000: 102 | 1,000: none |
| #442 TestAnOrphanIsNeverFreed... | 2,000: 4296451377303 | 2,000: none |
| #423 TestTheMountsRun...AcrossEachOther | 500 of the 2,000: none | 1,000: none |
| #441 TestStatusTellsTheTruthAcrossFaults | 2,000: 85935678003, 85935678213 | 1,000, both of those among them: none |
| #389 TestPurgersOnStorageNodes... | 2,000: none | 1,000: none |
| #411 TestNoSessionIsFenced... | 2,000: none | - |

Each issue's own seeds pass on the branch. A passing seed proves little where the schedule moved, so #423 was also run at its own commit with the fix alone, and #389 with the fix carried over by hand: both pass there.

## The causes

**#455, the auditor.** `rock-solid audit` reads the nodes one after another. When it found one disk with a read lease of a placement group and a moment later another, it took the first lease to run to its end, up to 4 s, and reported two readers at once. Since 88089bf4 a primary that takes a newer cluster map gives its lease up at once, so a plain rebalance looks like that. The second, confirming read finds another group in the same state, so the alarm came out confirmed, with exit code 4. I checked every disk at every step of both runs: never two leases of one group. The audit now fires only when a disk still holds the lease of an older interval *after* another was read holding a newer one's, or on two of one interval that overlap. The planted stale reader is still caught.

**#455, the halted voter.** With one control-plane voter halted on purpose and another just restarted, the leader cannot renew its lease for up to one lease time, by design, and hands out no map. The run had just declared the cluster settled and expected the map within 3 s. It now waits until two voters can grant a lease.

**#489.** The run wipes one disk and relies on the metadata group keeping two of three voters. Here the group was seconds old and had two voters, the third replica still catching up on a slow disk. The wipe took its majority; such a group waits for an operator, so every open waited too. The run now starts its faults once the group has three voters. b1226a6db does not cure it (tried), nor does 63d0b02a of base-goodbye (tried).

**Seed 102.** The guess in the brief is right. The run's daemon set a timer for its lease only while a flush was refused, so an idle one that held requests for a lapsed lease never woke. A real node has timers of its own.

**#442.** A new metadata leader asks a client to register its open files, though it has no address for a client that has not connected yet. In the simulator that failed dial gave the client a "connection lost", and swallowed the client's own greeting. In TCP the client sees nothing of it. The live session was evicted for not answering.

**#423.** On a change of the metadata leader a file's close can reach the new leader twice. The run delayed each request by its own random time, so the second copy could arrive after the daemon's next open and drop it, and the file was freed while open. One TCP connection keeps the order, and the daemon sends the open after both copies. e19b479d put more requests in order than this needs and hid a planted bug from another run; e99f84e1 narrows it to a close and an open of one file.

**#441.** (1) The run looked at the cluster map only when it judged a status, so it missed a map whose leader was stopped at once. (2) It dated a group's fault from an earlier disk's failure that had healed, and gave status 1.2 s where it has 7 s. (The commit message says about 5 s; 7 s is right.)

**#389.** A leader that takes or regains its lease counts each mount at a full 256 MiB of buffer until it hears from it. The run's disks are 256 MiB, so for about a second they refused writes as full. The run now sends such a write again, only while a grant is counted.

**#411.** 3ddde589 changes one line of the test, and is the commit from which the seed passes: a client stopped again in the very tick its stop ended kept clocks that stood still for good.

## What is left

- **A question of the design, from #389.** For about a second after a control-plane failover or a lapse of its leader's lease, storage nodes hold back 256 MiB per mount and pool. From reading `errnoOf` in internal/fsclient/io.go, a mount that writes through then gets "no space left on device" on a pool that is that close to its write limit, though it has room. With 100 mounts that is 25 GiB. I did not reproduce it with a mount. Text for an issue: "After a control-plane failover a nearly full pool answers ENOSPC for a second though it has room: the primary could hold or refuse for retry a write that only uncounted grants push past write_limit."
- No model was touched and none needed: no commit changes a protocol step.
- The seeds marked "of the" above were not finished in the time.
- `TestTheAdversaryCatchesAReadPastAWrite` in internal/fsclient finds its planted bug at about one seed in 100, here and on main. This branch moved its first seed from 957 to 107 (98368f71). It will go blind again with the next change of the schedule; a scripted test would end that.
- The commit message of 44318ec7 gives status "about 5 s" to notice a fault; the test's bound is 7 s.

## Checks

- `scripts/lint.sh` with MODEL_GATE_BASE=origin/main at 98368f71, main then at 09947567: every check passed; govulncheck skipped, as this machine cannot reach its database.
- Whole packages, `go test -count=1 -timeout 60m`: internal/fsclient at 98368f71; internal/node, internal/chunkstore, internal/meta, internal/sim, internal/ops, cmd/rock-solid and every other package of internal, cmd and tools at 12d6a911 or later. All pass. After 12d6a911 only test files of internal/fsclient changed. The first run of internal/fsclient failed three tests, which led to e99f84e1, the second one, which led to 98368f71; the first run of internal/chunkstore was killed for memory beside other runs, and passed when run again.
- New tests that fail without their fix: TestAPrimaryThatLeftBeforeItsLeaseRanOutIsNoSecondReader, TestAFailedDialToAnUnlistedNodeShowsNothingThere.
- The runs' planted bugs are still caught: TestAuditorCatchesPlants, TestStatusOracleCatchesPlants, TestADroppedAnswerFailsTheWriteBackRun, TestPlantedMountBugsFailTheMountsRun.
