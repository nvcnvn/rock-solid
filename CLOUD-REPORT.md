# Checks and review of cloud/base-modelgaps2: a disk the PG left

Tip 0060fc415 on 7d0285cb1, on a machine of 4 CPUs and 15 GB, 2026-12-23 and 24.

**Verdict: FIX.** Every check asked for passes. Two findings block. The new `deep-former-lost` configuration breaks `PrimarySource`, so the
nightly run would fail. Three new Go tests assert a table the leader does not make from the reports they send. Both are faults of the spec's
excuse and of the tests: I found no wrong answer by the code.

## Checks

TLC ran with 2 workers and other work beside it, so its times are not a measure of the budget.

| Check | Result | Time |
| --- | --- | --- |
| 1. `scripts/lint.sh`, `MODEL_GATE_BASE=7d0285cb1` | PASSED, govulncheck skipped | 195 s |
| 2. `ci-former-lost` | PASSED, 892,786 states | 957 s |
| `ci-former-left` | PASSED, 189,650 | 247 s |
| `ci-former-stale` | PASSED, 20,916 | 41 s |
| `ci-former-source` | PASSED, 174,458 | 193 s |
| `ci-unfound-ahead` | PASSED, 623,626 | 628 s |
| `ci-unfound-doubt-beside-lost` | PASSED, 77,104 | 70 s |
| `ci-unfound-disproved` | PASSED, 31,390 | 38 s |
| `ci-giveup-left` | PASSED, 39,201 | 32 s |
| `neg-unfound-ahead` | PASSED, breaks `PrimarySource` | 175 s |
| `neg-unfound-disproved` | PASSED, breaks `PrimarySource` | 7 s |
| `neg-unfound-former-dropped` | PASSED, breaks `FoundWhereHeld` | 10 s |
| `neg-former-forgotten` | PASSED, breaks `PrimarySource` | 7 s |
| `neg-former-gated` | PASSED, breaks `NoStranded` | 64 s |
| `neg-former-no-source` | PASSED, breaks `PrimarySource` | 35 s |
| `neg-former-stranded` | PASSED, breaks `NoStranded` | 38 s |
| `neg-former-lost-no-ask` | PASSED, breaks `PrimarySource` | 13 s |
| `neg-former-lost-no-source` | PASSED, breaks `NoStranded` | 13 s |
| 3. `internal/chunkstore` | PASSED | 1,172 s |
| `internal/node` | PASSED | 476 s |
| `internal/fsclient` | PASSED | 1,488 s |
| `cmd/rock-solid` | PASSED | 306 s |
| `internal/meta` | PASSED | 169 s |
| `internal/driver/uring` | PASSED | 89 s |
| `internal/loop/looptest`, `loop/nettest`, `chunkstore/storetest`, `driver/tcp`, `csi`, `ops`, `frontend/fuse`, `tools/fuselayers`, `tools/recalldata` | PASSED | 53 s or less each |
| 4. `scripts/conform.sh`, scripted and seeds 0 to 9 | PASSED, 93 traces, 48 of them of the epoch model | 1,023 s |

Some tests in these packages skip on this machine, such as those that need a raw device.
`deep-former-faults` and `deep-former-lost` were not on the list. The first ran only as a random simulation: 10 minutes, 3.1 million states, no break.

## Findings

### 1. BLOCKING, run: `deep-former-lost` breaks `PrimarySource`

`models/epoch/epoch.tla:3027` and `:3035`. Both writes are acknowledged on all three disks. Disks 1 and 2 restart past the first write's lost
record. The interval without disk 3 decides: the chunk is unfound, and disk 3 is named to read it from. Then disk 3 restarts past the second
write's lost record. No disk can prove the kept version any more, which is a real loss after three faults. The model records a loss of the last copy
only if no other disk `HoldsWhole`. Disks 1 and 2 still map the second write, so they count, though they cannot vouch for it (`Unproven`). No
excuse applies, and the invariant breaks at step 29.

- Replay: copy `review-checks-j/review_r.tla` and `review_r.cfg` to `models/epoch/`, then run TLC on them with the pinned jar:
  `java -cp <tla2tools-1.7.4.jar> tlc2.TLC -config review_r.cfg review_r.tla`. It breaks in 40 s. The spec, plan and constants are the commit's; the
  module only narrows the order.
- The code is right: `TestReviewAWriteNoDiskCanProveIsUnfound` plays the same losses, disk 3's first, and the chunk is unfound.
- Fix: a copy its disk cannot vouch for is no other copy (`last-copy-unproven.patch`, two lines). With it the replay passes whole, 208,088 states.
  `ci-former-lost` passes too (892,786 states), and both new negatives still break. The short order of the deep plan (`review_d.tla`) then goes past step 29
  with no break, to step 31 and 3.2 million states, and was stopped there by its time limit.
- Run `deep-former-lost` to its end before landing. I did not, and there may be another such order behind this one.

### 2. BLOCKING, run: three Go tests assert a table the leader does not make

`internal/chunkstore/former_lost_test.go:215` (its late half), `:242` and `:260`. In each a member restarts and asks for the end of interval 2, and
only then does the next table take interval 2's recovered report and forget disk 3. The leader does not take a recovered report beside such an ask
(`placement.go`, `!asked`), nor does the spec (`Reported`, `epoch.tla:562`). The helper `next` (`replica_paths_test.go:33`) does.
A report that overtakes the asks on its way to the leader could still be taken, but the tests hand it over after them.

- Replay: `go test -count=1 -run TestReview ./internal/chunkstore`. From the same reports and asks, `Next` still names disk 3.
- Under the leader's tables the write that `TestAWriteTheMembersLostInTurnAfterTheMoveIsUnfound` expects to be unfound is **read from disk 3**.
- Fix: `former-lost-tests.patch`. The helper refuses the report as the leader does, two tests take the report before the losses, and the late half
  goes. With the helper alone changed, exactly these three tests fail; with the whole patch all of `internal/chunkstore` passes (1,542 s).
- The same mistake is in words: `epoch.tla:2965`, "the table forgets e with that report, however late it arrives", the test's comment at `:210`,
  and point 5 of the commit message. The report that may come late is the *activated* one. The comment of `Forgotten` has it right.

### 3. MINOR, run: what the excuse in `PrimarySource` lets through

I counted the states of `ci-former-lost` it excuses, with a mark of whether the table still named disk 3 at each loss (917,623 states with the mark).

| The table named disk 3 at | States the new line matches | Excused by that line alone |
| --- | --- | --- |
| neither loss (the comment's first order) | 100 | 0 |
| the first only (the report between the losses) | 190 | 0 |
| both losses (the report after them) | 80 | 40 |

- It lets through no third order, and none of the 370 states has a source. The 40 are all #498's: the older line above it, "a lost record took the last copy"
  (`:3757`), already covers the rest. Without the new line `ci-former-lost` breaks at 28 steps.
- So the comment is wrong for `PrimarySource`: its line is only #498's half, and the fix of #498 should delete the whole line. In `NoStranded` the
  excuse is needed for both.
- Narrower, `excuse-narrow.patch`: it holds only while the chunk is unfound or the interval was asked to end. A primary that takes the chunk for found is
  then no longer excused. `ci-former-lost` passes (898,954 states). I did not run it on the deep plans.
- The older line is the wide one here. It stays true after a write still on its way lands on disk 3 and is read back: 18,960 states have a source again,
  and a bug that loses it a second time would not show. `last-copy-narrow.patch` ends it while a disk the table names holds the write.
  `ci-former-lost` passes (892,786 states).

### 4. MINOR, run: conjuncts whose removal nothing notices

I took out each conjunct alone and ran the two new negatives, or `ci-former-lost` where the change makes an invariant stricter.

| Taken out | Noticed by |
| --- | --- |
| `FormerNext` in `PrimarySource`, in `NoStranded` | `ci-former-lost`, 20 steps |
| `Forgotten` in `PrimarySource`, in `NoStranded` | `ci-former-lost` |
| `FormerNext`: the ask | `neg-former-lost-no-ask` passes |
| `Forgotten`: the `lsrc` record; `Released`: its whole condition | `neg-former-lost-no-ask` passes |
| `FormerDoubt`: `Unproven` | both negatives pass |
| `OnlyDoubted` in `PrimarySource`, `FormerDoubt` in `NoStranded`, the record of rot | nothing in ci; deep's plan in a shorter order (`review_d.tla`), 27 or 28 steps |
| `FormerNext`: `persIv`, `lost`, `miss` of the member, the whole member line, the disk line, `miss` or `Unproven` of the disk | **neither negative** |
| `OnlyDoubted`: the second line; `Forgotten`: `~Named`; the `lsrc` record: `HoldsWhole(d)`, the other disks | **neither negative** |

By the project's rule a conjunct counts as checked only once a verdict changes with it. Each in bold makes an excuse wider when it goes. Either
`FormerNext` can be shorter (the ask and the disk line say most of it), or it needs a negative where the disk that is left holds nothing.
Two rules stay open. Without the change to `Label` the short order breaks by finding 1 first, at 29 steps, so I did not see it break
`RightBytes`. Without `afterwrites` it reached 24 steps and 1.87 million states with no break. I did not try `RotTook` in the record that names a disk.

### 5. MINOR: what `SpecFormerLost` leaves out

It fixes four things. The write is taken in interval 2, once every node is there. Disk 3 never restarts. Every restart loses something. The plan
adds that losses come only after the removal and each node restarts at most once.

| Real order left out | In a deep configuration? | Extra run here |
| --- | --- | --- |
| Disk 3 restarts, clean or past a lost record | `deep-former-lost` | breaks `PrimarySource` in 28 steps, see below |
| A write taken before the move or after the removal | `deep-former-lost` | passes whole, 1,687,857 states, disk 3 not restarting |
| A clean restart among the losses | `deep-former-lost` | no break to step 29 and 1.6 million states, stopped by its time limit |
| A lost record **before** the removal | **none**: `deep-former-lost` has `aftermoves`, `deep-former-faults` no lost record | `ci-former-lost` with the losses at any point: passes whole, 1,357,946 states |
| One member loses twice | **none**, `MaxRestart = 2` is one restart each | not run |
| Both reports recorded and two new intervals, with two writes | **none**: `MaxTable = 5` leaves two tables after the move, ci has three | only read |

In the first row's run (`review_o.tla` with `review_o_O3.cfg`) #498's order comes first: a late activated report has the table forget disk 3 after both
members lost the write. The primary has not heard that table when disk 3 loses the write too. Every copy is gone, but no record says so: `HoldsWhole` reads
the newest table, which no longer names disk 3, and `Forgotten` reads the primary's, which still does. No committed configuration should reach it, as it takes six
tables and a restart of disk 3. The rule proposed in #498 keeps disk 3 named, so I expect it to close this too. Run this module again on that fix.

The commit's title, "with faults during the move and past a lost record", reads as if both at once were covered.

### 6. The negatives and the Go tests

- Both new negatives break for the reason they name. In `neg-former-lost-no-ask` disk 1 loses the last member's copy after the decision and nobody asks for the next
  interval. In `neg-former-lost-no-source` interval 3 has decided and disk 3 holds the write unread.
- Four of the nine Go tests carry their own plant, and each fails with it. I ran the other five under all 86 replica plants, one at a time. Each fails
  under at least one that undoes a rule: `lostCounts` serves the older bytes in two, `ownInterval` in two, and `neverUnfound` fails the test of a write
  every disk lost. MINOR: those five could name that plant, so that the test itself shows it can fail.

### 7. MINOR, only read: words

- `ci-former-lost.cfg:1` and `epoch.tla:4638` say one loss comes before the removal's interval decided and one after. The plan has every order;
  the trace of `neg-former-lost-no-source` has both before.
- `epoch.tla:3670`: the end of `NoStranded`'s comment now runs into `FormerNext`'s, and `NoStranded` stands 36 lines below it. Move the new
  definitions above `Removed`.
- `epoch.tla:171`, "or from the last but disk d, which the table forgets", is hard to read. Say: "or from every disk but d, which the table may forget".

## Files

`review-checks-j/`: `last-copy-unproven.patch` (finding 1), `former-lost-tests.patch` (2), `excuse-narrow.patch` and `last-copy-narrow.patch` (3); the modules
of the extra runs. `review_j.tla`, the count, needs `loss-mark.patch`.
