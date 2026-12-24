READY

# keepfix12: the findings on the kept buffers' first commits (#497)

`cloud/keepfix12-c`, 13 commits on `cloud/base-ctl11`, each fix folded into the commit it corrects, then this report. `cloud/keepfix12` and `-b` are earlier forms: `-b` differs from `-c` in one
number of a commit message, and the first form in two lines of the checklist as well.

**The cause of finding 1:** when a file owed nothing, its entry was ended in the memory the successor reads, but the machine kept the old fields. The same write made after a loss matched them, so it was
answered with no entry. A crash would then have cut it off with nobody told.

**One seed fails, on the reviewed commits too, not by a kept buffer:** see [A bug beside this](#a-bug-beside-this). I left it as it is.

## Per finding

Each test below fails without its rule (run, by taking the rule out), but for the two rows marked "no".

| Finding | What was done | Held by |
| --- | --- | --- |
| 1 | `keepTo` lets go of the entry's fields with the entry (`internal/fsclient/kept.go`) | `TestAWriteMadeAgainAfterALossHasItsEntry` |
| 2 | The plant's scan starts at seed 5 | the package passes both ways |
| 3 | `keep` in the drain's branch for a file gone (`io.go`) | `TestADrainRefusedLeavesTheEntryAsTheMachinesClaim` |
| 4 | The page says when a handle called lost is no loss: "A handle called lost is no loss by itself" in `kept-buffers.md`. **The review's test changed**, see below | `TestAHandleCalledLostWithNoEntryLostSomethingOnlyIfMarked` (no: it holds a rule of the page) |
| 5, the end | The code holds it whenever the entry holds bytes, as `Ent` does, so a trace can compare the two as they are. The `-kept` area checks it at every step | `TestAnEntryOfBytesHoldsTheirEnd` |
| 5, a commit that fails | A step, not a line in the head: `Refuse` takes a commit too, and `AckRefused` then does state, entry, unlock. `ci-refused` has it | `ci-refused` passes; `neg-clear-before-loss` still fails as it should (no) |
| 5, the append | `ci-append-other`: 6,227,312 states, the review's number. 120 s in `model-times.tsv`, half of 233 s here with 2 workers | itself |
| 6 | `resentFlush` in place of `resentFsync` | the two tests, as the review has them |

**Finding 4, where I disagree with the test, not the finding.** The review's test wants the state written *before* the commit to call nothing lost. It can't: a release of today needs that mark after a crash. Only a state write at
every commit would pass it. So the test now plays both cases: an entry ended by a commit leaves a lost handle with no mark, one ended by a refused flush leaves one with a mark.

**Finding 7:**

| Rule | Now |
| --- | --- |
| The review's four tests | taken; each fails without its rule |
| **The number stored last** | `put` goes through `copyWrites`, and `TestACutEntryLeavesTheLastWholeOne` cuts in that order. That alone did not hold it: the checksum covers the number too, so the test passed with the order turned round. It now also wants a half-stored copy to be the older by its number. A comment that said the checksum leaves the number out was wrong and is corrected |
| The tail first with a generation | `tailFirst`, which `writeState` and `TestACutStateWriteVoidsNoBuffer` both ask |
| `Unkept` on an unheld handle | `TestAReleasedHandlesFilePastTheIndexIsNamedAsNotKept` |
| `listFirst`'s look at the place | `TestTheStateListsAMovedAppendUnderNoLock`, which also holds that an append listed already costs no state write |
| `AllocAt` at `maxLive` | `TestAPoolAtItsMostBuffersTakesNoneAtItsPlace` |
| `keep` in the drain's reply | `TestADrainsReplyEndsAClaimTheSizeCovers` |
| `keep` for a file gone, in `commit` | the line went: `commitLost` does it, and nothing is owed otherwise (read) |
| `keep` in `release` | `TestAReleaseLeavesNoEntryBehind`; it matters only where a release dropped writes, which a plant does |
| A full index tried again for the same claim | `TestAWriteOverItselfTakesAFreedPlace` |
| `saved` in `tellNow` | stays with no test: without it one state write more |

## A bug beside this

`go test ./internal/fsclient -run '^TestAMountsHistoriesKeepTheirInvariantsWritingBack$' -seed 1149133001 -kept=true` (fresh seed) fails: a program does not read back the end of its own answered write.

- **Not of this change:** `cloud/base-keep12-b` fails the same way at the same operation. It passes there and here without `-kept`.
- **What happens (run, with prints added):** the file has 3,392 bytes committed, and this node wrote [0, 4592). The flush succeeds. Then `served` (`internal/fsclient/io.go`) reads a purge entry still pending and ends the file at
  the committed size, so the READ at 4096 is answered empty and the read stops at 4096.
- **Where I think it is (read, not proven):** `served` came with f0898beb, in `cloud/base-ctl11`. It does not ask whether the write is newer than the truncate, as the drain does by the `ctime`. So a mount that keeps nothing should be able to
  meet it too; `-kept` only shifts the run. origin/main has no `served`. It needs a scripted test and an owner.

## Checks

4 CPUs, side by side, so the times are long. The Go code, models and scripts checked are those of the final tip.

| Check | Result |
| --- | --- |
| `internal/fsclient` whole, all 864 tests in 16 parts | passed with and without `-kept` |
| `internal/core`, `internal/frontend/fuse`, `internal/meta` | passed |
| `cmd/rock-solid`, `internal/node`, which import them | passed, 331 s and 960 s |
| 100 fresh seeds from 1149132910 of 18 seeded runs, both ways | 35 of 36 passed; the one failure is the seed above |
| keepbuf and loss, every `ci` and `neg` | 37 of 37 and 15 of 15 |
| Recall and purge traces, seeds 0 to 39 | 361 files, the same bytes as the base's |
| `scripts/lint.sh`, `MODEL_GATE_BASE` at the base, `pool_room_test.go` formatted and not committed | passed, 139 s |

- An entry's store costs no more through the list: `BenchmarkSetEntry`, 7 runs each in turn, median 50 ns against 54 ns before, no allocation.
- The review does not list its 18 runs. I took those of `scripts/seeds.sh` for this package that write back, copy, truncate, adopt, lock or undo.
- That seeded run stopped at the failure, so I ran its last 8 seeds apart: passed.
- Lint failed once at `rwx-bench.py`'s own test, as I had started it with SIGINT ignored; started normally it passes.

## Beside keepbuild2

Its 7 commits apply on this branch with one conflict, in `internal/fsclient/kept_test.go`: `resentFlush` and the name `closeFirst` against its new `keptSuccessor`. I did not build or test the result. Its successor sets `written` from the entry's end, which
finding 5 now fills for writes inside the size too.

## What is left

- The bug above.
- The `deep` configurations were not run. `deep` and `deep-unlink` have a refusal, so the new step gives them more states than their commit message counts.
- `scripts/pathcost.sh` and `scripts/fault-cost.sh` beyond what lint runs: nothing changes with nothing kept.
- No mailbox note was there at any look.
