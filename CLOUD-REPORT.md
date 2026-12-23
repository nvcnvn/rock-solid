# Review of peering's answers in pages (#466)

`cloud/base-pages` at 171c4c468, against 8d91c2418, on a cloud machine (amd64, 4 CPUs, 15 GB). Several runs shared it, so times are upper bounds.

**Verdict: FIX.** The protocol part holds: no answer or list was put together wrongly in any state the design allows. But seven tests fail at
the tip and pass at 8d91c2418, so the gate would refuse it. All seven are fixed in the tests, not in the product. One line of product code
(finding 2) is worth adding in the same round.

## Part 1: the checks

| Check | Result | Time |
| --- | --- | --- |
| `go test ./internal/chunkstore` | **4 fail**, 1,120 pass, 8 skip | 729 s + 2,165 s |
| `go test ./internal/node` | **1 fails**, 152 pass, 1 skips | 521 s |
| `internal/sim` and every other package that imports a changed one | **2 fail**, both in `internal/fsclient`; the rest pass | 3,864 s |
| `scripts/lint.sh`, `MODEL_GATE_BASE=8d91c2418` | passes; govulncheck cannot reach its host here | 387 s |
| `scripts/fault-cost.sh` | passes | 225 s |
| `scripts/pathcost.sh --check epoch` | passes | 15 s |
| `scripts/models.sh ci peerpages` | passes, all seven negatives break the property they name | 91 s |
| `scripts/conform.sh`, chunkstore's epoch traces, seeds 0 to 5 | passes | 1,384 s |

- `internal/chunkstore` ran in two parts. The kernel killed the first for memory, with my other runs beside it, 450 tests before its end. I ran those 450 again with less beside them, so
  every test of the package ran to its end once.
- Lint's first run failed in `rwx-bench.py`'s selftest because I had started it with SIGINT ignored; the run above had signals as usual.
- **The 16 moved plants are each caught at the very seed they were moved to.**
- Two plants nobody moved are no longer caught at their seed, both in `internal/fsclient`:

| Plant | Seed | Caught at the tip | At 8d91c2418 | Over seeds |
| --- | --- | --- | --- | --- |
| `dropEveryTake`, adoption run | 2 | 237 of 300 | 260 of 300 | 0 to 299 |
| `readPastWrite` with the adversary, not without | 957 | 3 of 300 (928, 956, 1060) | 4 of 300 (957, 958, 960, 1163) | 900 to 1199 |

## Findings

### 1. BLOCKING (run): seven tests fail at the tip

Messages go at other times now, and these tests rest on one exact time or seed. The chunkstore ones failed every time (4 runs or more), the others on both runs I made. Replay: `go test -count=1 -run '^<name>$' ./internal/<package>`.

| Test | Why | Suggested fix |
| --- | --- | --- |
| chunkstore `TestARefillOnADiskTwoPoolsShareCompletesWhileBothAsk` (`grant_refill_test.go:91`) | its setup gets no grant on 10 of 24 seeds, 9 of 24 before; seed 1 now is one | seed 2, passes on both |
| chunkstore `TestARecoveryAckCarriesAFreshFill` (`replica_recover_test.go:597`) | reads the count up to 200 µs before the ack arrives | `c.runFor(1000)` before the check |
| chunkstore `TestAMemberDeadAcrossAFailoverIsMarkedDownOnItsPrimarysReport` (`detect_cluster_test.go:616`) | 2.0001 s against a bound of 2 s; passes at 9 other start times | a bound 0.1 s longer |
| chunkstore `TestHeldWritesAreOrderedAgainOnlyIfNoOtherPrimaryLed` (`replica_epochs_test.go:53`) | a primary waiting for a cut-off disk keeps `PeerTimer` armed, once a second and no hot loop; the helper `quiet` does not know it as periodic | `PeerTimer` in `quiet` (`replica_test.go`) while a page or part is out |
| node `TestMountsWriteBackUnderTheLeadersGrants` (`nodes_wb_test.go:927`) | none of its 11 seeds shows a recovery read; 2 of 22 do, 4 of 22 before | `wbSeeds` 12, which adds seed 27 |
| fsclient `TestPlantedDropAtEveryRestartFailsTheAdoptionRun` (`planteddrop_test.go:24`) | plant missed at seed 2 | seed 3, caught on both |
| fsclient `TestTheAdversaryCatchesAReadPastAWrite` (`runchecks_test.go:696`) | plant missed at 957 and the 100 seeds after it, 11 minutes of scan | start at 956 |

The four chunkstore fixes were run and pass. `nodes_wb_test.go` says amd64 and arm64 runs of a seed differ, so check them on both.

### 2. MINOR (run): a list logged between two pages does not raise the answer's number

`replica_peer.go:507` (`persisted`); only `left.go:25` raises it. If a list of the same interval lands after page 1, the member's last page says "decided 3" while page 1
still says "not listed". The primary then trusts the older version and **drops an acknowledged write on all three disks**. 8d91c2418 keeps it, whether the list lands before or after the answer.

It needs a second peering in one interval, and I found no way there today: the control plane promises that a restarted node's first table is never older than one it held
(epochs.md, "Restarts"; the code does send only under the lease, on an established connection). So it is a missing second line, not a loss an operator can meet. But the model's `PrimaryRestart` allows just this, and the branch claims to cover it.

- Replay: `go test -run 'TestReviewAnAckedWrite|TestReviewAListLogged' ./internal/chunkstore`. Both fail at the tip **on purpose**.
- Fix: `r.pager.answerNo++` in `persisted` when `rp.Err == nil`. With it both pass.

### 3. MINOR (run): the model leaves out that change

In `peerpages.tla`, `Collect` logs a list and leaves the member's `list` as it was. With the list changed there and the number not, TLC breaks `AnswerWhole` in 17 steps; with the number raised, `ci` passes (1.29 million states). Fix: put it in, with a negative for it.

### 4. MINOR (run): five rules no test holds, though breaking them loses parts of answers or lists

Each was removed alone; the scripted tests of the branch and 12 seeds of the seeded runs passed.

| Rule | Without it | Held by |
| --- | --- | --- |
| `replica_pages.go:226`: `Last` counts images too | images past the list's end are never sent | `TestReviewListsInPartsCrossALossyLink` |
| `replica_peer.go:553`: the member may ask for part 0 again | a lost last acknowledgment stops the PG for good | same |
| `replica_pages.go:219`: the window holds for parts | parts pass the window | same |
| `store_peer.go:66`: a page is cut at its limit | pages longer than asked for | `TestReviewPagesOfAnySizeAddUpToTheWholeAnswer` |
| `store_peer.go:492`: a version in doubt is only on its own page | a chunk is named twice | same |

Fix: take the two tests; each runs in seconds.

### 5. MINOR (run): one silent disk undoes the memory limit

A PG that waits only for a silent disk gives up its place but keeps its answers. If every PG must hear one silent disk of a past interval, all are held at once: 372 MB against 70 MB for a million chunks. The operator guide's 0.4 GB still covers a million; its 1.2 GB for 5 million likely does not (about 1.8 GB if it scales). Fix: say so in epochs.md and raise the guide's second number.

### 6. MINOR (run): each event pays for every waiting PG

`peerSend` walks all leads after every event of the loop, client writes to active PGs too: 2.4 µs with 32 PGs waiting, 9 µs with 128, 49 µs with 512, no allocation. It lasts as long as one PG waits. Fix: skip it unless a page, part, ack, table or timer came.

### 7. MINOR (run): some unmoved plants now need a scan

At the tip, but not at 8d91c2418, these are caught past their first seed: `TestPlantedClientBugsBreakTheClientRun` (52, now 110), `TestPlantedBugsBreakChunkHistories` (41, now 60), `TestAPlantedFreePastTheReplayFloorFailsTheFaultsRun` (31, now 48), `TestPlantedGrantRoomBugsBreakTheRefillRun` (0, now 1) and `TestTheRotRunLosesAWriteOnEveryCopyInSomeSeeds` (1, now 2). They pass, but use up the scan budget.

## Part 2: the answers

1. **Pages of two moments.** Not in any state the design allows. 100 random runs with 1,600 restarts, 600 rebuilds and 1,700 changes, most aimed between two pages, put together 1,064 answers, 383 of several pages: each was what the store said at one moment. The same run catches both a primary that ignores the number and a member that does not raise it. By kind of change:
   - Writes, recoveries and lists of the interval wait for activation, or make the member answer nothing meanwhile. A list of an earlier peering is finding 2.
   - A give-up's drops, a second peering and a PG split come with a new interval or table, which ends the peering (read, not run, for the split).
   - A restart or a rebuilt index changes the run. A disk its PG left raises the number.
   - A flush, checkpoint, merge or cleaned segment changes nothing a page shows (read; the runs include them only as they happen).
   - `Full` is set page by page and may differ between pages. It only says whether a down member can be a source, chunk by chunk, so I see no harm (read).
2. **A list logged in part.** No. 36 crashes, one at each step from the first part to activation, with the disk's open writes landed and not: 6 left the whole list with its decision, 30 none of it. The member then reports the earlier decision, asks for the next interval, and every acknowledged write reads back.
3. **Waiting for ever.** Not found. 64 runs with 2 to 5 members, one place and a window of two, with silent, slow, restarted and removed disks: every PG was active within 41 ms of the last table. With one disk 1.5 s late, PGs without it were active in 20 ms and those with it in 12.5 s.
4. **Memory**, a million chunks in 128 PGs (a pool cannot have 100): 70 MB at most, 61 MB with an empty replacement disk, 43 MB kept after. See finding 5. This counts the primary's answers and decisions, not its store.
5. **Mixed versions.** All four peering messages changed (ask, answer, list, acknowledgment). Between the two builds **no PG peers**: of a million random messages none decodes on the other side, so nothing is misread. `status` for the node shows `dropped loop N: K frames of kind peering ask that did not decode`. That is allowed until v0.1.0 is tagged, and upgrade.md's "Builds that change a wire" says to stop everything. But nothing tells the operator that *this* build is such a one: say it in the release notes.
6. **Rules removed one at a time:** 39 tried.
   - 17 fail one of the branch's own new tests, and 3 more only older or seeded ones.
   - 5 matter and are held by nothing: finding 4.
   - 3 are doubled by the peering's unique ID, so their loss changes nothing.
   - 11 are held by no test of their own, and by reading cost at most time or memory: late parts last, a decided PG's place, own list sent twice, part 0 starting afresh, any part number acknowledged, an acknowledgment freeing the window, forgotten parts, one page a pass, the timer after an own page, the second send of a pass, and the check for a list in flight (it failed only a plant bound to a seed). They had 12 seeds each, so a rare effect could hide.
7. **The model.** It says what the code does but for finding 3. Each negative breaks its property for the reason its header names.
8. **The most work in one pass** (busy machine, index in memory):

   | Work | 7,800 chunks a PG | 62,500 | 250,000 |
   | --- | --- | --- | --- |
   | read a page of 800 | 5 to 9 ms | the same | the same |
   | take a page | 10 ms | 16 ms | 46 ms |
   | decide | 26 to 52 ms | 193 ms | 561 ms |
   | hand a whole list to the log | 11 to 19 ms | 289 ms | 899 ms |

   For #490 cut the list first: it is the longest, and the primary logs its own right behind its decision, so the two add up. Then the decision, which can go by ranges of chunks, as answers come in key order. Pages are bounded already.
9. **Docs.** True where I checked, plain, and by topic. To add: findings 2 and 5.

## Not checked

- Real disks and TCP, arm64, `deep` of peerpages, `scripts/seeds.sh`, the conform plants.
- The 5-million-chunk rows of epochs.md, and the garbage they mention.
- Memory of an empty replacement disk on the member's side.

The branch's tests are `internal/chunkstore/review_pages_*_test.go`; they never land as they are.
