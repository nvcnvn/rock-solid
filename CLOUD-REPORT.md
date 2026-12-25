READY to gate, on `cloud/base-batch1225f-3`, once that base has the fixes for its own failures (four tests of `internal/node`, two files over the size limit: [below](#what-the-base-itself-fails)).

# #419, third round: one copy wins, and a disk that lost part of a write says so

**The rule:** until the chunk is written again, a copy of a given-up chunk counts only on a disk that persisted the PG's newest decision since the give-up and lost no record since; while there is no such decision, peering takes the primary's copy, or the first member's that holds the version.

It needs no message, log entry or table field.

| Commit | What |
|---|---|
| `258003207` #405 | first now. It builds and passes its tests without #419 |
| `926d3e6a1` #419 | unchanged |
| `c6e7885aa` | F1, and the design's line on a snapshot's freeze |
| `c89b1220e` | a fifth case I found, see [New](#new-found-on-the-way) |
| `ad85541b1` | F2, F3, F4 and M2, with the model |
| `faf74d0ae` | M1 |

`cloud/lostfix5` and `-b` to `-d` are earlier states of the same work: `-b` is on the old base, `-c` and `-d` failed lint on two lines of mine. Drop them.

**Mailbox:** two notes found, both on the new base. I read them late, after the checks on the old base, moved the commits and ran the Go checks again. One conflict, in `internal/node/device.go` (`Device.settle`): the base waits for a new drive's format there and #405 reports a block it reads again; both are kept.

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

On the final tree unless said. All ran on 4 shared CPUs, so times are upper bounds.

| Check | Result |
|---|---|
| `scripts/lint.sh`, `MODEL_GATE_BASE=755a5622b` | stops at `sizes.sh` on two files of the base. With those two set aside in a scratch checkout, every check passed |
| `internal/chunkstore`, `disklog`, `ops`, `meta`, `loop/looptest`, `cmd/rock-solid` whole | 1,224, 410, 244, 760, 166 and 217 passed; 8, 0, 0, 1, 1 and 18 skip themselves |
| `internal/node` whole | 216 passed, 1 skips itself, 4 fail; the same 4 fail on the base alone |
| the random histories, 2,000, each in both modes, first seed 9302663900 | passed (old base; `internal/chunkstore`'s code is the same) |
| all 53 seeded tests of `chunkstore`, twice their own count, `SEEDS_RANGE=2148410299` | passed. Six of them also over range 2148410298 on the old base |
| conformance: scripted; seeds 0 to 39; all four parts of the plants | passed, every plant caught that should be |
| conformance, 10 fresh seeds from 520845 | passed (old base) |
| `fault-cost.sh`; `pathcost.sh --check epoch` | passed, no baseline moved |
| TLC, 116 epoch configurations: the give-up, former, full, lost, unfound, doubt, sources, parks and left ones, ci and neg | passed (old base; `models/epoch` is the same byte for byte) |
| #405 alone, on the old base | `disklog` whole; the lost-record, recovery, golden and plant tests of the other packages; passed. On the new base it was only built and vetted |

Two TLC runs were killed for memory when I ran too many at once (`ci-giveup-mute-away`, `ci-giveup-mute-again`). Both ran again and passed. Two of my queues hit their time limit and went on from the test they stopped at.

`-away`, `-full` and their negatives changed after the first commit (a smaller plan); the numbers above are of the committed form.

### What the base itself fails

Seen on `755a5622b` without my commits:

- `TestAPurgeFromBeforeARestoreFreesNothingOfTheRestoredFile`, `TestAnUnfoundChunkIsAllASweepLeaves`, `TestARefusedChunkIsAllASweepLeaves`, `TestStoppedGroupsHoldUpNoOtherChunkOfASweep` (`internal/node`): the four your note names.
- Lint: `docs/design/protocol-models.md` has 61,737 bytes (limit 61,440) and `internal/sim/scheduler.go` 1,003 lines (limit 1,000). The gate will stop there. I left both alone.

`internal/node/device.go` is at 1,000 lines exactly after #405, so the next change there has to split it.

## Not checked

- The other epoch configurations, about 230, and every deep and heavy one. Outside a give-up of unfound chunks the new operators change nothing (read).
- The hosted round (`round.sh`), as I may start no workflow; its seeded tests outside `chunkstore`.
- The "not covered" case above: read, no test.
- The fifth case in a whole cluster: its test asks the store what it reports and gives that to the keep rule.

## Left

- The base's two size failures and four tests.
- The purge status text in `internal/ops/drainwait.go` has M1's flaw ("no disk that is up holds the chunk's newest copy"). It belongs to #418's pages, so I left it.
- `cloud/rotheader` works on `disklog` recovery too. I changed nothing there beyond #405 as it was.
