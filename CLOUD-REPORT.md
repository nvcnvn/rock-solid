READY: FIX first. The rule is safe: I found no way to lose a write or to refuse a waiting one. But one large hole punch on a healthy pool now keeps a mount's loop busy for minutes (finding 1), and the base fails lint (finding 2).

# Review of cloud/base-wait14 (#503)

Reviewed at 8eff800dc, against cloud/base-room13 (4e92ac010). No note was in the mailbox. My tests are `internal/chunkstore/review_wait14_test.go` on this branch; they are not meant to land as they are.
**Two of them fail, each for a finding:** `TestReviewTimeOfAPunchOfAWholeFile` (1) and `TestReviewAFencedMountKeepsWhatItKnewOfTheMadeCount` (3).

# Findings

**1. BLOCKING, cost, run at the client. `client.go:482` (`number`): each event compares every queued write with the first write of each made PG whose window is full.**
`fallocate --punch-hole` is one call to the client however long it is (`fsclient/fileops.go:107`, read), a punch for each 4 MiB chunk. Past 4,096 chunks (16 GiB) the rest queues, and every answer walks that queue.
The client's own time for one punch, all PGs healthy, answers in order, on an idle machine:

| Chunks (hole) | Base, any PG count | 128 PGs | 1,024 PGs | 4,096 PGs |
| --- | --- | --- | --- | --- |
| 4,096 (16 GiB) | 0.07 s, once 0.34 | 0.04 s | 0.05 s | 0.05 s |
| 8,192 (32 GiB) | 0.2 s | 0.6 s | 1.6 s | 1.8 s |
| 25,600 (100 GiB) | 2.3 s | 9 s | stopped at 15 s with 1,479 answered | stopped at 15 s with 517 answered |

That is about 10 ms an answer at 1,024 PGs and 29 ms at 4,096, on the loop that serves the whole mount. In longer runs the 1,024 case took 33 s and 36 s, or was at 3,491 and 5,091 chunks after 40 s.
So one call on one file slows every other file of the mount: the kind of stall #503 is about, with nothing broken.
Fix, not tried: a list of unanswered and queued writes for each made PG, as the function's own `ponytail` comment names, so that an answer looks only at its own PG's queue.

**The brief's question 5, from the same code** (one healthy 100-byte write and its answer, idle machine):

| Writes that wait, each in its own stopped PG | None queued behind | One more queued behind each, past the window |
| --- | --- | --- |
| 0 | 3 µs | 3 µs |
| 64 | 4 µs | 14 µs |
| 1,000 | 11 µs | 2.1 ms |
| 4,000 | 20 µs | 31 ms |
| 10,000 | 71 µs | 406 ms |

- One stopped PG with 10,000 writes queued: 0.23 ms for each healthy write.
- 10,000 waiting writes that all come due in one call: 45 to 58 ms, as `oldest` also walks (`client.go:585`). At 4,000, 13 to 19 ms against 3 on the base.
- The kernel keeps at most 64 background requests at the daemon, so thousands of waiting writes need thousands of blocked threads, or finding 1's punch.
- Memory (read): a disk keeps at most 4,096 entries and one watermark for each session and PG, as before.

**2. BLOCKING for the gate, run, not this change's: `internal/chunkstore/pool_room_test.go:61` is not formatted.** `scripts/lint.sh` stops there. The line came with 59d364076, which is in base-room13. With `gofmt -w` on that file, uncommitted, all of lint passes.

**3. MINOR, run at the client: a mount forgets the made count when its session changes.** `fsclient/mount.go:452` makes a new `Client`, which learns from the table it is given. A mount that ran since before a split, and is then fenced, stalls the whole pool again, though the process knew better.
The commit and `chunkstore.md:107` say only "a mount that starts after a split". Fix: hand the old client's `made` to the new one; a pool's made count never changes, so that is safe. A purger's client is made anew each term (`node/purge.go:129`) and has the same limit.

**4. MINOR, run: three lines have no test that fails without them.** Each mutant passes the 34 client and window tests and the new split tests.

| Mutant | What a user would get | My test that catches it |
| --- | --- | --- |
| one ID past the window (`> RequestWindow+1`) | a write that the primary drops as malformed, so it never lands | `TestReviewTheWindowsEdge` |
| `sameMade` no longer compares pools | a split pool's stall reaches the other pools | `TestReviewAWriteThatWaitsHoldsUpNoOtherPool` |
| a pool no table named yet counted chunk by chunk (`return 0`) | IDs past the window, as in the first row | `TestReviewWritesBeforeTheFirstTableKeepTheWindow` |

The first is lost coverage: the old `TestAClientTakesNoIDPastTheWindow` fails for one ID more and for one fewer, the rewritten one for neither. Fix: take the three tests.

**5. MINOR, read: the limit that stays is written for developers only.** `chunkstore.md:107` states it, and it is still true (`TestReviewAMountStartedAfterASplitStillStalls`). An operator doubling `pg_count` reads nothing of it: `config.md:40` does not say that the count can be raised, and
`troubleshoot.md:126` says a PG below `min_live` "stops its writes". Fix: a sentence in both: after `pg_count` was raised, a mount started later may stop all its writes to that pool while one PG is stopped.

# The brief's questions

1. **Is the group the same for all? Yes.**
   - `Split` is set by the one place that changes a PG count and carried after that (`placement.go:325`). It is in every form of the table: whole, delta, and the control plane's record. The count can only double, and nothing removes a pool.
   - A client that sees `Split` 0 therefore holds the true made count; any other client counts over the whole pool, which is wider and so safe.
   - A client that counts over too little loses the write: the node answers `Stale`, and nothing at the node can notice.
   - Run: `TestReviewNoDiskTakesAnUnheardWriteForAHeardOneAtAnyTables`, the real client against the real resend tables. Pools of 1 to 8 PGs, up to 3 splits, up to 5 mounts that start at any table or none and may keep an old one,
     disks that log any copy in any order at any later table. 3,000 seeds pass, with 6,378 late copies answered `Stale` rightly. The change's two plants fail on 50 and 34 of 50 seeds.
2. **Sent again after its trim: safe.** The same run has disks away, refills into an empty table and the oldest write of a group never answered. A late copy through an old primary is in the author's `TestAMountsWritesLandOnceAcrossSplits`, 100 fresh seeds.
3. **Mixed versions: proven for messages and rules.** With comments stripped, `resend.go` and `wire.go` are the same code before and after. Over all eleven commits, the only other node files that changed are `replica_plants.go` and `replica_recover.go`, by one test plant.
   An old mount names an older write than it must, which is safe. I ran no old binary beside a new one.
4. **Model against code: the states are reached.** I asked TLC for each, with a history of what happened while write 1 was sent and unanswered. All seven were found:
   - `ci-trim-split`: a split and then the other half's trim, and the other order;
   - `ci-trim-halves`: a new primary before and after such a trim;
   - `ci-trim-halves-refill`: an answer after the move to disk 3; a late copy of a trimmed write waiting at disk 3; and the same with disk 3 holding the watermark.

   The spec has no "made PG": it trims any write whose client heard it, and the two negatives show what too small a group does. That the code's group covers every PG a disk marks is shown by the Go tests, not by TLC.
   No configuration has a split and a new primary in one run, and no conformance trace has a split. The Go runs have both.
5. See finding 1. 6. See findings 3 and 5.
7. **The new tests against their names:** ten mutants of `client.go`. Six fail the tests that name their rule. Three pass, finding 4. One (`c.full` not kept) changes nothing but speed.

**The nine moved commits:** `git range-diff` shows eight unchanged and the ninth, `conform.sh`, differing only where the base's new `./internal/node` line also gets `SEED`. That is right. `releasing` in `locks.go` is still read by traces alone.

# Two failures that are the base's too

- **Conformance, `primaries-679545230` and `resend-679545230`:** no step for line 362 and for line 379, both `recoveredlate` with v 0 and iv 2. base-room13 gives the same traces byte for byte and is refused at the same lines.
  A primary's own copy of a chunk to version 0, made for interval 2, is mapped after the PG reached interval 4. Cause not settled. Replay: `FIRST=679545230 COUNT=1 RUN='^TestConformResendSeeds$|^TestPeeringKeepsAcknowledgedWritesAcrossPrimaries$' scripts/conform.sh`
- **`TestTheSwarmRunKeepsItsInvariants`, seed 328842101:** the calls on name "s1" fit no order. The same history on base-room13; origin/main passes that seed, which may only mean that its run differs. Not looked into, and worth a look before base-room13 lands.
  Replay: `go test ./internal/node -run '^TestTheSwarmRunKeepsItsInvariants$' -seed 328842101 -seeds.first=328842053`

# Checks

On 8eff800dc, four CPUs shared, so times are high.

| Check | Result | Time |
| --- | --- | --- |
| Whole `tools`, `chunkstore`, `fsclient`, `node` | pass | 27 s, 55, 24, 13 min |
| 100 fresh seeds from 328842053, 17 seeded tests with resends or splits | 16 pass; the swarm run fails at the seed above. Its process stopped there, so I ran the one seed after it by itself: passes | 52 min |
| Conformance: scripted traces | 53 pass | 16 min |
| Conformance: resend, primaries and voters, seeds 0 to 39 | 200 pass | 23 min |
| Conformance: the same, 20 fresh from 679545228 | 98 pass, 2 refused, as above | 13 min |
| TLC: `ci-trim-split`, `ci-trim-halves`, `ci-trim-halves-refill` | pass | 785, 176, 1,589 s |
| TLC: `ci-resend-trim` and `ci-resend-fence-trim`, each with `-in2` and `-after2` | pass | 119 to 819 s |
| TLC: `neg-trim-counts-half`, `-first`, `neg-resend-trim-on-answer`, `-no-watermark`, `-fence` | fail as they must | 6 to 586 s |
| `scripts/lint.sh`, `MODEL_GATE_BASE` at base-room13 | fails on finding 2; passes with that file formatted | 7 min |

# Not checked

- Finding 1 through a mounted file system, and finding 3 through a whole mount: both were run at the client, and the callers read.
- An old release beside this one; `ci-trim-halves-refill` on a hosted runner, whose limit is 2,000 s (1,589 s here with 2 workers beside other work).
- The recall conformance traces and models, and the epoch configurations with no trims: they belong to the nine moved commits, and I checked the move alone.
