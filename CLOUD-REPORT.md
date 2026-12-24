READY: LAND fea4229b7 and 916ebc343 (#529, #530). Nothing blocks them; 3 follow-ups and 2 nits below. The batch's base fails 4 other tests, since 23c431b63 (#526), and one fresh swarm seed fails at main too.

**Why land.** The bug costs a healthy machine its session and its unsynced bytes, while a storage process is merely stopped. The change ends that. A mount that is really gone still leaves by its session's lease, held or not. What gets worse needs a daemon that is broken but still renews its session, on a disk its own programs keep busy.

## First, for the gate: the base is red without this change

Four tests of `internal/node` fail at base-batch1224e-4, at the reviewed commits' parent cf66fe3b7 too. They pass at main (d9af85a15). `git bisect` over the batch names **23c431b63** (`node: a new drive is reported open only once its format is on the disk`, #526) for both kinds:

- `TestAnUnfoundChunkIsAllASweepLeaves`, `TestARefusedChunkIsAllASweepLeaves`, `TestStoppedGroupsHoldUpNoOtherChunkOfASweep`. The first two find a chunk refused for 28.7 s where they want 30. The bisect ran the second. All three still fail at base-batch1225f.
- `TestAPurgeFromBeforeARestoreFreesNothingOfTheRestoredFile/frozen`: three chunks freed since a restore began. I did not look into whether that is the test's timing or a real loss, and it fails at base-batch1225f too. **Look at this one before the batch lands.**

Replay: `go test ./internal/node -run '^(TestARefusedChunkIsAllASweepLeaves|TestAPurgeFromBeforeARestoreFreesNothingOfTheRestoredFile)$'`

## Findings

The tests named are on this branch, in `internal/driver/tcp/review_unread_test.go` and `internal/meta/review_openheld_test.go`. Three fail on purpose; do not land them.

### 1. FOLLOW-UP: on a busy disk a wedged mount is evicted after many minutes to hours, not after a lease (run)

`Driver.Unread` (`internal/driver/tcp/hold.go:193`) says "held" from the first refused buffer until the connection is drained to its end (`driver.go:279`). Frames are read all that time. A mount with more writes under way than the pool takes in therefore reads as held nearly always, though all it said has been read.

`TestReviewSilenceOnADrainedConnectionCounts`, 240 s of the simulated clock, small frames always finding room:

| Pool frees 32 KiB | Closes | An answer is read within | Counted as silence in 240 s | So a 10 s lease takes about |
| --- | --- | --- | --- | --- |
| each 20 ms | 0 | 0.64 s | 8.82 s | 4.5 min |
| each 100 ms | 0 | 3.2 s | 5.72 s | 7 min |
| each 1 s | 0 | 7 s | 2.19 s | 18 min |
| never | 29 | not read | 0.29 s | 2.3 h |

The last column is worked out from the one before it. `TestReviewAWedgedMountThatWritesToABusyDiskIsEvicted` shows the owner's side with 1 pass in 40 counted: no eviction in 6 leases, and another mount's open is still refused `ErrGrace`. With the old count (plant `heldCounts`) it came after 10.2 s.

- **Who waits:** every other machine's open in that metadata group, and a truncate's purge (30 s before).
- **What it takes:** a daemon that lost a request and renews its session, whose programs keep that same loop's pool full. I know of no way there but a bug in the daemon, so this is no reason to keep #529.
- **The commit's claim does not hold at real shares.** Its message and `metastore-keys.md` say such a mount "still goes"; `TestASilentMountHeldBackNowAndThenIsEvicted` holds the connection half of the time.
- **A rule for an issue, not tried:** leave out a hold only while it lasts or if it ends in a close. When it ends with the connection drained, everything the mount sent was read, so add the held time to the count. The count must then start again at each re-registration step heard, or a mount with many files is evicted between steps.

### 2. FOLLOW-UP: the gap needs two faults, not three (run, TLC)

916ebc343, `asks.tla` and `metastore-keys.md` say a restart, a hold **and a lost message**. The hold's own close loses the message. `asks.tla` with `ci-held`'s constants but `MaxBars = 1`, `MaxLost = 0`, `MaxHolds = 1`, `Full = 10`, `MaxBar = 3` violates `NoHealthyEviction` in 14 s. It does so with `HeldUncounted = FALSE` too, so this change did not bring it. Without a hold it passes, with a message lost as well.

- **How likely (worked out):** rare. The mount must stay unheard for 10 s outside holds, and answers within milliseconds once it may. So the restart must keep it from serving for nearly the whole 10 s, as when a storage node is dead at that moment, and holds must follow at once. For a drain's 30 s it is close to impossible.
- **A small rule that closes it:** the owner's ask says how long ago its count began, held time included. The control plane also drops an ask whose count began before the session's last bar ended; past `maxRestarts` it takes the ask as now. The owner starts a new count after each ask anyway.
- **Checked in a scratch copy of the spec:** `NoHealthyEviction` and `AnsweredOrFenced` pass with one hold, with two, and with one hold and one lost message; `AskEnds` passes with one hold. These used small constants (`Silence` and `Full` 5, or 4 for `AskEnds`), at which the present rule fails. So it keeps no dead mount there. It needs a field in `KindEvict`, counted on both clocks.

### 3. FOLLOW-UP: the spec cannot see finding 1 (run, TLC)

- **`AskEnds` rests on `MaxHolds`.** With holds not limited, it fails for a wedged node: held for ever, its count stands still. With held time counted it passes. (I made `WF_vars(Tick)` `SF_vars` in both, or holds without a tick between them hide the result.)
- **`SilentEvicted` says nothing of a held node.** `mute` stands still in a hold, as the owner's count does, so the property follows the rule rather than checking it.
- **The spec's hold is stricter than the driver's.** `Heard` needs `~held`, while the driver delivers frames in a hold. That is safe for `NoHealthyEviction`, and it is why the model shows no finding 1.
- `NoHealthyEviction` is still said of every case it was said of before: the other configurations set `MaxHolds = 0`. Bars and holds together are said to be unchecked, which is true.

### 4. NIT: a connection nobody answered reads as unread (run)

With the pool full to its last block, the hello of a connection being dialed finds no buffer and holds it. `Unread` is then true of a peer that sent nothing: 58.8 s of 60 (`TestReviewADialNobodyAnswersIsNotUnread`). It needs a mount cut off from the owner alone, whose address the node knows, and not even small frames finding room. Asking for `d.peers[i].known` in `Unread` too fixes it: tried in a scratch copy, the package's other tests pass.

### 5. NIT: `ownership.ran` serves only the plant `graceByTime` (read)

`internal/meta/openreg.go`, `progress`. Its comment reads as if the owner used it.

## The brief's questions

1. **A mount that is gone.** Its session lapses at the control plane whatever the owner holds, and the table that fences it ends the grace period and the drain: `TestReviewAFencedMountHeldBackEndsEveryWait` passes. The worst case is as before. A stopped process or a cut network is the same, as neither renews. Only a mount that still renews can wait long: findings 1 and 4.
2. **Ways an answer comes.** A mount runs on loop 0 and sends its registration and drain answers straight to the owner's device loop, so one connection carries them, also on a node with storage and a mount (read). A new connection takes the held one's place at its hello, and what it says is read: `TestReviewANewConnectionTakesTheHeldOnesPlace` passes. The loop stops reading peers nowhere else (`loop.go:678`, read). It misses none that waits; it says "unread" of one that is read in findings 1 and 4.
3. **The count.** It starts at zero with each new term and each table answer that lists the sessions, and after each ask. A table taken again leaves it alone (`TestReviewATableTakenAgainLeavesTheCount`, passes). A session fenced in a table stays marked so in the owner's wait. Off the leader lease nothing counts, and both clocks must pass (read, unchanged).
4. **The model:** findings 2 and 3.
5. **The gap:** finding 2.

## Checks

On 4 CPUs, side by side. Code at 916ebc343.

| Check | Result | Time |
| --- | --- | --- |
| `scripts/models.sh ci asks` | pass: 3 `ci` configurations, 7 negatives each by the property it names | 105 s |
| `internal/driver/tcp`, whole | pass | 3 s |
| `internal/meta`, whole | pass | 128 s |
| `internal/node`, whole, in 16 parts | 4 tests fail, all at the parent too (above); the rest pass | 12 min |
| Seeds 64445190635 and 128849019919 | pass, **but at the parent cf66fe3b7 too**: on this base they no longer reach the case | |
| The same two at main and at cloud/evictlive | fail at d9af85a15, pass with the change | |
| `TestAStoppedStorageProcessResumesEveryLoop`, 200 seeds from 100027109200 | pass | 2,038 s of CPU, in 4 parts |
| `TestTheSwarmRunKeepsItsInvariants`, 200 seeds from 93524631500 | 199 pass, seed 93524631663 fails, at main and the parent too (below) | about 17 min of CPU, in 5 parts |
| `scripts/lint.sh`, `MODEL_GATE_BASE` at cf66fe3b7 | pass | 265 s |

So on this base the scripted tests hold #529, not the seeds.

**A bug of main's, met by the swarm run:** at seed 93524631663 a read of 65,536 bytes of inode 7, held from 49.7 s to 63.5 s, is answered with 4,096. The failure is the same at d9af85a15, cf66fe3b7 and 916ebc343. I found no open issue whose title names it, and did not look for the cause. Replay:

    go test ./internal/node -run '^TestTheSwarmRunKeepsItsInvariants$' -seed 93524631663 -seeds.first=93524631650

## Not checked

- Real disks, a real network, a real cluster. The shares of finding 1 are of the real driver over unix sockets on a simulated clock, not of a measured disk.
- The mount's side of the same thing: a daemon short of buffers holds the owner's connection back and does not read its asks. The owner cannot tell that from silence (read; older than this change).
- `deep.cfg`, conformance traces, `fault-cost.sh` and `pathcost.sh`; the brief did not ask for them and cloud/evictlive reports them passing.
- The cause of the 4 failures of 23c431b63.

Mailbox: no note found.
