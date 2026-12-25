READY, on `origin/main` at `5ceeef18d`: F1 to F4, M1 and M2 are fixed, #405 stands first, and every check of the brief passed, some of them on an earlier base ([which](#checks)).

# #419, third round: one copy wins, and a disk that lost part of a write says so

**The rule:** until the chunk is written again, a copy of a given-up chunk counts only on a disk that persisted the PG's newest decision since the give-up and lost no record since; while there is no such decision, peering takes the primary's copy, or the first member's that holds the version.

It needs no message, log entry or table field.

| Commit | What |
|---|---|
| `a3d2c6f34` #405 | first now. It builds and passes its tests without #419 (run on the old base) |
| `4b1182945` #419 | unchanged |
| `2063cff5b` | F1, and the design's line on a snapshot's freeze |
| `db1155948` | a fifth case I found, see [New](#new-found-on-the-way) |
| `a3f1c3956` | F2, F3, F4 and M2, with the model |
| `a932e8701` | M1 |

This branch is `cloud/lostfix5-f`. `cloud/lostfix5` and `-b` to `-e` are earlier states of the same work: drop them.

**Mailbox:** four notes found. I followed the last, of 08:50: the commits stand on `origin/main`, not on `base-batch1225t`. One conflict on the way, in `internal/node/device.go` (`Device.settle`): main waits for a new drive's format there and #405 reports a block it reads again; both are kept. On the rule of #337, that a header proving another record says nothing of its own data: F1's fix and the fifth case below go only by records replay took whole (read).

## Findings and fixes

Each repro of the review is a test now, and failed before its fix.

| Finding | Cause | Fix | Tests |
|---|---|---|---|
| F1 | the log entry naming a write's writer does not say where the write begins, so a lost record between it and the first blocks went unseen | the first blocks must lie in the writer's record or the next one (`Store.unbroken`) | `TestADiskThatLostTheFirstBlocksOfAWriteDoubtsIt`, `TestADiskThatLostPartOfAWriteIsRefilledBeforeItServes`, `TestAnAcknowledgedWriteIsNotServedInPartAfterOneGiveUp`, and random histories (`TestAVersionReportedWholePastLostRecordsIsWhole`, now a seeded test) |
| F2 | only disks that still hold the chunk were asked whether a copy was chosen | the newest decision is the newest any reply names; a disk down for a full log, or one the PG left, refuses the read itself | `TestADiskAwayAtTheChoiceIsNotTakenOnceTheChosenDiskIsGone`, `TestAFormerDisksCopyIsNotTakenForTheChosenOne`, `TestAFullDisksCopyIsNotTakenForTheChosenOne` |
| F3 | a disk that lost its list alone still names the decision | a disk answering lost does not count | `TestADiskThatLostItsListingIsListedAgain` |
| F4 | the rule had no end | it covers only versions no newer than the give-up | `TestADiskHoldingAWriteAcknowledgedAfterTheGiveUpKeepsItsCopy`, `TestAGiveUpChoosesNoCopyOfALaterWrite` |
| M1 | `status` and `explain pg` sent operators after a disk that may not exist | "no disk up can prove whole ...; give it up, again if you did before" | the two text tests of `internal/ops` |
| M2 | `give-up.md` promised what F1 and F2 broke | the section is rewritten around the rule | |

### New, found on the way

**A disk could serve old data with no error and no give-up, after two bad sectors.** Run; it is on `main` too, so older than both commits.

1. A disk loses the record of an acknowledged write, with a newer write of the chunk above it. It reports the chunk in doubt. A checkpoint passes the record.
2. The PG lists the chunk on it for a refill. Before the refill the disk loses the record of that list alone.
3. The decision's marker still ended the doubt at replay. The disk said "whole", was left off the next list, and kept the block as it was before the lost write.

TLC showed it as soon as a restart could lose a list alone. Now a marker replayed after a lost record ends no doubt. Test: `TestAChunkStaysInDoubtPastADecisionWhoseListIsLost`, with the plant `markerEndsDoubt`. It has no issue number; I opened none.

## The model

`Unchosen` and `KnowsChoice` hold the rule. `ChosenCopyStays` is an invariant now: a decision notes the bytes it took, and any later copy at that version must have them, whichever disks went since. `TookByLoss` is the review's narrower one. Beside `Unbroken` the spec says that it does not see F1, and names the test.

| Configuration | Result, 4 workers on this machine |
|---|---|
| `ci-giveup-mute-away` (F2: three members, the chosen disk goes down) | 1,050,623 states, depth 49, 489 s |
| `ci-giveup-mute-full` (F2, a disk down for a full log) | 153,115 states, depth 46, 64 s |
| `ci-giveup-mute-list` (F3) | 95,769 states, depth 36, 49 s |
| `ci-giveup-mute-written` (F4, new `HolderStaysOff`) | 13,401 states, depth 39, 8 s |
| `neg-choice-forgotten`, `neg-source-forgets-choice` | violate `ChosenCopyStays`, 11 s and 8 s |
| `neg-lost-keeps-choice` | violates `SameCopies`, 25 s |
| `neg-given-up-for-ever` | violates `HolderStaysOff`, 5 s |

Each negative has its plant and test in `scripts/model-rules.tsv`.

- The chosen disk is marked down in these plans, not declared lost. That is enough for F2.
- To keep `-away` in its budget, disk 1 loses one of the chunk's writes and disk 3 the record of another chunk. A wider form (disk 1 loses any record) passed too: 1,589,595 states.
- A disk the PG left has no configuration of its own: `KnowsChoice` covers it in the spec, and a Go test runs it.

## Not covered by the rule

A disk that persists a choice whose interval never activates, then leaves the PG or fills up before the next choice, and is read once the disk chosen there is gone. It knows of a decision since the give-up and cannot tell that it was not the last. The review left this open too; for a member that is up it is closed now.

**The simpler protocol,** if the rule ever needs another condition: the peering gives the copy it takes a version of its own. Every other copy is then older, no rule about copies is needed, and this case goes too. The price is a new kind of log entry that older releases cannot read, and a version no write made, in replay, the resend table and the model. `give-up.md` says so under "Rejected".

**What the rule costs:** a chunk given up and never written again is copied to a disk that missed a decision, even if it had the chosen copy. If the other holder dies before that ends, one more give-up is needed, and takes the same copy.

## Checks

On 4 shared CPUs, so times are upper bounds. `models/epoch` and `internal/disklog` are the same on every base I used, so TLC did not run again.

| Check | On main's tip with my commits |
|---|---|
| `scripts/lint.sh`, `MODEL_GATE_BASE=5ceeef18d` | every check passed |
| `internal/chunkstore`, `disklog`, `meta`, `ops`, `node`, `loop/looptest`, `cmd/rock-solid` whole | 1,237, 410, 771, 244, 226, 166 and 217 passed, none failed; 8, 0, 1, 0, 1, 1 and 18 skip themselves |
| conformance: every scripted trace, and seeds 0 to 39 | passed |
| the 10 seeded tests closest to the change, twice their own count, `SEEDS_RANGE=2148410300` | passed |
| `fault-cost.sh`; `pathcost.sh --check epoch` (in lint) | passed, no baseline moved |

| Check | On an earlier base (main has changed `internal/chunkstore`'s client and links since) |
|---|---|
| TLC, 116 epoch configurations: the give-up, former, full, lost, unfound, doubt, sources, parks and left ones, ci and neg | passed; holds for main as it is |
| all 53 seeded tests of `chunkstore`, twice their own count, `SEEDS_RANGE=2148410299` | passed |
| the random histories, 2,000, each in both modes, first seed 9302663900 | passed |
| conformance: all four parts of the plants; 10 fresh seeds from 520845 | passed, every plant caught that should be |
| #405 alone | `disklog` whole; the lost-record, recovery, golden and plant tests of the other packages; passed |

Two TLC runs were killed for memory when I ran too many at once (`ci-giveup-mute-away`, `ci-giveup-mute-again`). Both ran again and passed. Two of my queues hit their time limit and went on from the test they stopped at. `-away` and `-full` got a smaller plan on the way; the numbers above are of the committed form.

`internal/node/device.go` is at 1,000 lines exactly after #405, so the next change there has to split it.

## Not checked

- The other epoch configurations, about 230, and every deep and heavy one. Outside a give-up of unfound chunks the new operators change nothing (read).
- The hosted round (`round.sh`), as I may start no workflow; its seeded tests outside `chunkstore`.
- The "not covered" case above: read, no test.
- The fifth case in a whole cluster: its test asks the store what it reports and gives that to the keep rule.

## Left

- The purge status text in `internal/ops/drainwait.go` has M1's flaw ("no disk that is up holds the chunk's newest copy"). It belongs to #418's pages, so I left it.
- `cloud/rotheader` and the fix of #337 work on `disklog` recovery too. I changed nothing there beyond #405 as it was, so whichever lands second rebases over #405's files alone.
