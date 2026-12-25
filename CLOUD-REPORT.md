RUNNING: only seeds still go; the verdict so far is LAND

Review of part 2 of `cloud/base-refill524` (55a4674c3 and 71504144c; #524, #554). Branch `cloud/review-refill2` stands on 71504144c and holds tests and this report, no product code.
None of the worst outcomes of the brief could be shown: no old or partial copy counted as the kept version, no acknowledged write was covered, no give-up's dropped copy came back on this build.

# Findings

1. **FOLLOW-UP, run. A split of the pool still leaves the chunk unfound, as #524 describes.** Not worse than main.
   - Where: `internal/chunkstore/replica.go:594`. When `pg_count` changes, `splitOff` drops the pool's recoveries before `dropRecoveries` sees them, so nothing calls `LandCopy`.
   - What an operator sees: they double `pg_count` while a refill is held, the disk the group left is lost, and the chunk reads as unfound though disk 1 holds the acknowledged version whole. No wrong bytes.
   - Replay: `go test ./internal/chunkstore -run TestReviewACopyLandsWhateverEndsItsInterval/split`. It is **red on this branch on purpose**, and on part 1 too.
   - A fix that I tried and did not push: call `LandCopy` in that `DeleteFunc`, with the guards `dropRecoveries` has. The test passes, and so do the split, former and unfound tests and 200 seeds of each of the two split runs.
   - Why it matters for the commit: it says `Fixes #524`, and `epochs.md` ("The primary's own copy counts once its log holds it") says that the disk maps the copy as it takes the table that ends the interval. Neither is
     true for a split. No trace shows it, as no traced run splits a group. I would put the fix in before landing, or leave #524 open.
   - #554 does not come back this way (read): the table that splits takes no give-up, a give-up drops chunks only of an activated interval, and that interval's decision maps the copy first.
2. **FOLLOW-UP, run. The older build's log.** The gap is as the author says. `TestReviewALogOfAnOlderBuildAfterAGiveUp` holds it: block 0 reads one value with disk 1 leading and another with disk 2, both with status OK;
   with a checkpoint in between both read alike. See "The older build's log" below: rare, and the repair is three lines.
3. **FOLLOW-UP, run. The rule "a copy not durable yet lands once it is" had no test.** With `LandCopy` limited to durable copies, every test of the branch that I ran for it passed. Three of the new orders (`not-durable*`) fail then.
4. **NIT, run. The spec's new step is taken by no trace.** `RecoverReplay` for the running disk is never in the coverage of the scripted or the 60 seeded traces: `tools/tracedata` puts the copy's line before the table's, so the
   check takes it as `Recover`. That is sound, a copy that became durable after the table is accepted too, and the old behaviour is refused. But only TLC checks the step itself.
5. **NIT, run. Conditions of `LandCopy` and its caller that nothing needs:** see question 6.

# The brief's questions

**1. When the copy maps.** Every order below ends with the disk it was read from cut off, and reads block 0 with disk 1 leading and then disk 2.

| Order | Result |
| --- | --- |
| records not durable as the interval ends; two intervals at once; then a give-up, a write and a restart | the last acknowledged write |
| the write of the copy fails, or the node dies before it is durable | refused, and right again once the source is back |
| the older table again, then the new one twice | the last acknowledged write |
| a checkpoint while the copy is held, or after it landed, then a restart | the last acknowledged write |
| **index rebuilt in place** while the copy is held, in flight or landed, also with a give-up | the last acknowledged write |
| a write or a punch held meanwhile; a whole-chunk punch and a write after; a write over a snapshot | right, and the snapshot still reads the version before |
| the primary cut off, a write under another primary, then back with its held copy | the later write |
| a refill read from a disk whose own copy landed so | right: disk 2 is refilled from disk 1's landed copy in every order |
| a split | **unfound**, finding 1 |

A purge and a truncate were not scripted: to the store both are punches.

**2. Peering before the copy is durable.** It waits, as it did before: `PeerState` refuses a group while any record of it is on its way. The wait is one disk write and ends when that write lands or fails. It holds up the chunk's group, not
others. With a hundred chunks waiting for a refill, one copy is under way per target, and the next interval activated after 4,050 us (same primary) and 5,100 us (other primary), the same as with the copies left held.
`scripts/fault-cost.sh`: pass, no row moved.

**3. A copy past a lost record.** No order read old bytes. A whole-chunk copy lost its record of block 0, 300, 600 or 1023 at a restart, before or after the next decision, with a write since or not: 80 of 120 reads were refused, 40 came
right from the other disk, none was old. With nothing lost all 30 were right.

**4. The older build's log.** It needs all of: a give-up from a report older than the refill, on a refill that was held then; a write to the chunk since; and less than 64 MiB logged on that disk since (`MaxReplayBytes`: checkpoints go by
volume, not time, so an idle disk can stay in that state for long). An upgrade restarts every disk, so where these hold the first restart does it. The loss: parts of one chunk differ between two disks, with no
error. The scrub does not find it, as each copy matches its checksum (read). The only tag is `v0.0.0-edge` and the operator's guide asks for test data only, so I would not hold the landing for it.
**A repair is cheap.** In `Index.revert` (`internal/chunkstore/giveup.go:216`), list the chunk at the entry's version and interval when `ch.Recovered > e.Version`. The live path never meets that, as `Revert` drops
the chunk whole then. Tried: both disks read alike afterwards, and of the give-up, revert, unfound and former tests only the author's check that the plant diverges changed, as it must.

**5. The models.** Both new `neg-*` are rules the code can break: `chunkstore.lateCopyListed` is the plant of both, with a test each. `conform.sh plants` refuses it at the copy's line (81 of 87), and `sourceUnproven` at line 74 of 89.
The author's guards that can go from the spec with nothing failing, taken out of the code for a read that names a version (`recoveryAsked`):

| Guard | In the code |
| --- | --- |
| `KnowsChoice` | relied on: `TestAFormerDisksCopyIsNotTakenForTheChosenOne` fails |
| `~Unproven` | relied on: `TestADiskThePGLeftPastALostRecordIsNoSource` fails |
| `miss = NoMiss` | nothing fails: the read names the version, and that check already refuses the disk |
| `Newest`, for a full disk | nothing fails |

So the first two should stay in the spec though no configuration needs them.

**6. Each rule of the code taken out once.**

| Taken out | Fails |
| --- | --- |
| the call of `LandCopy`; the `mapResolved` at its end | both of the author's tests |
| `!Relay` | `TestConformScriptedLateRelay` |
| landing a copy not durable yet | only the new orders, finding 3 |
| `ID == id`, or `Recover` | nothing: each implies the other, as a chunk has one recovery |
| the version older than the interval | nothing: it matters only under plants, as its comment says |
| `rc.req != 0` in `dropRecoveries` | nothing: no request has ID 0 |
| `gatedHeld` leaving a held copy out of the report | `TestAPrimarysGatedRecoveryCopyRaisesNoVersion` |
| `images` leaving it out | nothing |

**7. With #551's fix** (a1d23b0de and ae3d653ec on this base): no order needs both. The store logs again only what a restart would hold back, and a refill's copy is never that (read). All new tests give the same result there.

# Checks

