NOT READY: one seeded run fails on this tip and not on the base with that seed (32566900, a gap in the test's excuses as far as I can tell), and the fresh round on the final tip is not complete. The code and every finding are done.

# Finish #482: a late second copy of a request changes nothing

Drop this commit before landing. The four commits to land are the first-parent line under the join commit: `git log --first-parent`,
tip 805701d7a, on `origin/cloud/base-stack-g` (cc95dc5f8), as the coordinator's notes asked. I found notes three times (base-stack-e, base-stack-g, no phone messages) and followed each.

**The join commit.** I pushed the plain rebase as a first milestone and folded the fixes into it afterwards, which without a force
push could only go up as merges. Each join has the tree of its first parent and changes nothing. One milestone in between
(69ff600c8) held only two of the four commits, by a mistake in my script; the next push had all four again.

## To decide first

1. **`TestTheMixedClientsRunKeepsItsInvariants` seed 32566900 fails here, and passes on base-stack-g and on main.** A write fails with `EIO` that the
   test does not excuse. Read from its trace: daemon 0's session 54 was fenced while a process still held a lock taken under it, and from then on the
   daemon refuses every change of the mount until that lock is let go (`leftLocks`, `fsclient.go`), as it is meant to. Another process then opened
   and locked a second file and its write was refused so. The excuse looks for a fault during the write alone. It fails with the mark planted out too, and this
   change touches neither the rule nor the excuse; the runs' new request numbers led the seed there. Not shown: the same on the base at another seed. I did not change the test.
   `go test ./internal/fsclient -run '^TestTheMixedClientsRunKeepsItsInvariants$' -seed 32566900 -seeds.first=32566704`
2. **`recall-mixed-32566726-2` breaks `ExtensionNeverExposes`** in the conformance check, on base-stack-g at the same line, and not on main. Not this change,
   but by its name bytes could show that nobody wrote. Not looked into. `RUN=TestConformRecallMixed FIRST=32566726 COUNT=1 scripts/conform.sh`

## Findings

| # | Done |
| --- | --- |
| B1 | Fixed, not with the diff of the review. That one reads on after the hello while the dial's own frames wait, so what the peer sends right behind its hello takes pool buffers on a held link, which the room work rules out. Now a dial reads its peer's hello alone, which needs no buffer, then queues its own frames, then reads on. The 8 s of the hold count anew from the hello, or a peer that stalled 7.9 s lost the link though it had answered. A peer that says nothing for 8 s still ends the dial, if frames are held. `docs/design/modularity.md` has the exception. Five tests in `unheard_test.go`; taking out each of the five lines fails one |
| B2 | A Txn's sending and its answer (`sendTxn`, `TxnDone`) are in `internal/fsclient/txn.go`; `fsclient.go` has 845 lines. `run_test.go` passed the limit too, by the check added below: the makers' fields are now a struct in `runmake_test.go` |
| B3 | Starts at seed 1159. On the new base the 101 seeds from 957 miss the plant here too, and 1159 catches it |
| M1 | The base's `scanAll` does the same; kept, the review's diff left out |
| M2 | In `scripts/seeds.sh` with 100 seeds, and in `seed-times.tsv` |
| M3 | Not this change. See below |
| M4 | The three tests taken over, and two new ones: `Dial` refuses a first frame that is no hello, and the `bug` line of `status` |
| M5 | Done: from the first request numbered below an earlier one the mount names no oldest, and logs it once. So one call may fail, not every such one. The seeded runs found my first version wrong: it took the mount's own `RELEASE`, numbered 0, for one. Every run of whole daemons now checks this |
| M6 | In the commit message and `docs/design/file-frontend-ops.md` |
| M7 | The review's test is taken over; `docs/operator/concepts/guarantees.md` tells users, and how to end it |
| M8 | Both corrected; the second message says its rows come with the code |

## The conformance check (M3, and 30 fresh seeds)

- **M3:** `recall-truncate-8-3` finds no step on base-stack-c and base-stack-g too, at the same line as on my tip; main passes seed 8. The trace is the same
  byte for byte with the mark planted out. An old drain ask (ID 3) came after ID 8: the daemon rightly does not cut its writes for it, the spec's late ask does. A gap
  between the spec and the code, left as it is.
- **Fresh, 336 traces from seed 32566704, 333 pass.** `purge-run-32566717`: fails on main at the same line. `recall-mixed-32566726-2`: above. `purge-truncate-32566725`: only here
  at that seed, with the mark planted out too. A daemon fenced a moment ago, which does not know it yet, sends an open, and the spec has no step for it;
  main fails the same way at seed 640108627.

## Where the mark meets the changes on names and direct writes

- **A call that goes again under one ID for as long as another node changes its name** (`rm`, `mv`, an open with `O_CREAT`). It is in hand
  all that time, so no request of its mount names an oldest above it, and the mark stays at or below its number. Its second ID is one higher.
  Test: `TestAnOpenThatGoesAgainAndAgainIsNoLateCopyUntilItIsAnswered`, new: other calls of the mount are answered in the same directory between the tries.
- **A request whose Txn went twice.** Both copies have one key. While the call is in hand the record answers the second; after it the mark refuses it.
- **A failure recorded before it is answered.** The record kept a late copy off only until it was removed, at the mount's next change
  in the directory. Without the mark the copy did its work from then on. The three interleaving runs now let every copy still under way arrive
  after that change: without the mark they fail.
- **The check of a CREATE that is final only once it went twice** stays needed: until the mount's next change there is no mark above the call.
- **A probe that is itself refused** ends the call with `EIO` once, and does not probe again (`TestAWaitedCallTakenForALateCopyFailsAndIsCounted`).
- **Direct writes.** Each WRITE's Txns go under its own number while it is in hand. The kernel's truncate after a failed write sends no
  Txn, so it has no late copy. The daemon's own commits have no number; they compare the ctime, which every truncate moves. No new test.

Left, read and not run: an open that went twice, then lost a race on its directory's parent, and was interrupted, answers `EINTR` with no record. Its
first copy could make the file if the directory moved back before the mount's next change. It is so on the base; `unsure` in `retry.go` leaves CREATE out.

## Checks

Three tips had the same four commits: E is the work on base-stack-e, G on base-stack-g (2d59d71bc), F the final one. F differs from G in one line of a
test file (the harness fix below). All seeds start at 32566704, drawn here.

| Check | Tip | Result | Time |
| --- | --- | --- | --- |
| `scripts/lint.sh`, `MODEL_GATE_BASE` at the base | G | PASSED | 1,122 s |
| `internal/fsclient`, whole | G | PASSED | 1,631 s |
| `internal/node`, whole | G | PASSED | 817 s |
| `internal/meta`, whole | G | PASSED | 167 s |
| `cmd/rock-solid`, whole | G | PASSED | 336 s |
| `internal/driver/...`, `loop`, `sim`, `ops`, `frontend`, `trace` | G | PASSED | 123 s |
| `scripts/models.sh ci replay connect`, 9 configurations | E | PASSED | 56 s |
| `scripts/pathcost.sh --check`, all 7 models | E | PASSED | 103 s |
| `scripts/fault-cost.sh` | G | PASSED | 102 s |
| `scripts/conform.sh`, the recall and purge traces, 30 seeds | E | 3 of 336 FAILED, above | 3,151 s |
| 300 fresh seeds of each of `internal/meta`'s 20 seeded tests | E and G | PASSED | |
| 100 fresh seeds of `internal/node`'s | G | 21 tests PASSED; 2 in part, no failure | |
| 300 fresh seeds of `internal/fsclient`'s | E, some G | 14 tests PASSED; 13 in part, 2 seeds FAILED | |
| 12 seeds from 32566800 of five `internal/fsclient` runs, and `sizes.sh`, `go vet` | F | PASSED | 77 s |

**The fresh round is not complete**; the four hours ended. Parts that ran, each an even share of the seeds:
- 3 of 4: `TestAMountsHistories...Copying`, `TestTheMountsAdoptionRun...ClosingSilently`, `...Copying`, `...WritingBack`, `TestTheTruncateRun...ClosingSilently`
- 2 of 3: `TestTheTruncateRunKeepsItsInvariants`, `...RecreatingFiles`, `...WithXattrsAndLinks`; 3 of 5: `TestTheMountsAdoptionRunMakesEachNameOnce`
- 2 of 4: `TestAMountsHistories...ClosingSilently`, `...WritingBack`, `TestTheMixedClientsRunKeepsItsInvariants` (a third part failed at seed 32566900)
- 1 of 4: `TestTheMountsLapseRunKeepsItsInvariants` (a second part failed at seed 32566804, fixed below)
- `internal/node`, 4 of 6: `TestAResumedProcessEndsItsLeaseBeforeItsMountsSession`, `TestAStoppedStorageProcessResumesEveryLoop`

**A failure of my own found by the round, fixed:** `TestTheMountsLapseRunKeepsItsInvariants` seed 32566804. The runs' harness, changed by the second commit, handed the mount the
kernel's queued requests without telling it first that its lease had run out, which the real frontend does. One line in `rundaemon_test.go`; the seed passes with it.

**The base's, since fixed there:** `TestTheTruncateRunKeepsItsInvariants` failed on base-stack-c and -e, 1,389 truncates where it asked for 1,400.

## Left

- The decision on seed 32566900, then the rest of the fresh round on F, and lint on F.
- `ExtensionNeverExposes` on the base, and the two gaps between specs and code above.
- Not checked: `deep` configurations, a real cluster, `scripts/fuse-review.sh kernel`.
