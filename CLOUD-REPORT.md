READY: review of #501 (cloud/emptysettle-e at c53d743f3): LAND. No BLOCKING finding, five MINOR ones. Two tests on this branch fail: they are findings 2 and 3.

No way found to free bytes somebody wrote, to lose an entry's space or to leave a file stuck. No note was in the mailbox.
The tests are `internal/meta/review_empty17_test.go` and `internal/fsclient/review_empty17_test.go`; they are not meant for main.

## Findings, all MINOR

1. **`OwnGapReadsZeros` was relaxed further than its false alarm needs, and the commit message names the wrong configuration** (models/purge/purge.tla:1179). Run.
   - The message of 4af95cfff says `ci-settle-empty` failed the old property. As committed it does not: the old form passes it whole (1,139,041 states).
     With its one write, no write there ever has a stale byte past the size its node holds, so the property's first half checks nothing in it, and taking
     #509's rule out (`ReadAsksPurge <- ReadAsksNot`) passes it too.
   - The false alarm is real with `MaxWrites = 2`, `WriteOffsets = {3, 5}`: the old form fails in 15 s with `MaxCrashes = 0`, as the author describes: the node had just taken the cut's attributes.
   - The new form excuses every byte past `Served` while a truncate's entry is pending, also on a node that still holds the attributes from before the cut.
     The code does not look at the entry there (`served`, internal/fsclient/io.go, asks only when `unpurged`; read), so such a read does return those bytes. That case was promised and is now unchecked.
   - Suggested: `(b >= Served(w.n, w.i) /\ Held(w.n, w.i) = Current(w.i))`. It passes `ci-settle-empty`, and that two-write configuration with `MaxCrashes = 0` whole
     (10,234,285 states, 1,449 s, 1 worker). With `MaxCrashes = 1` it held for 9,037,938 states to depth 25, where I stopped it. Correct the message, and keep a configuration that reaches the relaxed case; none does now (the old form passed the base's; read).
2. **Entries that can't be read take the room of ones left for a chunk** (internal/meta/purgerleft.go:96). Run: `TestReviewUnreadEntriesCrowdOutNoLeftOne` fails.
   Both share `left`, 4,096 long. When unread ones fill it, a file whose chunk can't be freed is no longer named by `status`, and its punch goes out on every pass (7 times within one `PurgeRetry` in the test) instead of after 10 s.
   It takes thousands of such entries. Suggested: a list of their own, or a smaller bound for them.
3. **A file is named by why its entry was first left, not by what the entry is now** (internal/meta/purgerleft.go:97-98). Run: `TestReviewAnEntryReplacedIsNamedByWhatItIsNow/left,_then_unreadable` fails.
   An entry left for a chunk and then replaced by one this version can't read is still reported as "can't free chunk", so the operator looks at a PG. It takes a newer client's write under an older leader.
   Suggested: `unread` sets `why` to `LeftUnread` on an entry it finds, and `since` anew.
4. **`TestAFileCutToNothingUnderALookIsNotStuck` does not guard the settle's rule** (internal/fsclient/emptysettle_test.go:63). Run.
   - With the guard of `FS.Settle` taken out it still passes, since the decoder now reads the entry and the test's purger removes it. It fails only with both halves of the fix out.
     The rule itself is guarded in `internal/meta`, by two tests.
   - Its "a truncate up" and "an fallocate" never reach `ErrSettled`: neither reads attributes beside its look.
   - Suggested: check that no Txn puts an entry with `Count() == 0`, and have another call of the node read the attributes under the look, as `TestReviewACallWhoseNodeReadTheCutBesideItsLookStartsAgain` does. That one reaches it in all three calls.
5. **No test covers the step from the purger to the facts** (internal/node/facts.go:213-216). With the line that raises `Pending` taken out, the node tests I selected by name (facts, purge, status) pass, and no node test names `Unread`.
   Without that line `status` would say "no entry pending" again, which is what the commit fixes. Suggested: a node test with an entry of three bytes.

Smaller, read only: the advice of `purge_stalled` in internal/ops/rules.go:95 does not mention an entry that can't be read, though the status line does.

## The brief's questions

1. **Readers of an entry.** Every caller of `DecodePurge` outside tests was read.
   - Merge: 13,356 merges of a truncate's range with 819 empty settles (chunk 0 to 0, at a chunk's end, in the hole) lose no chunk or byte, never keep the settle's mark, and read back. Run.
   - Truncate and unlink that cut something put a cut's entry; ones that cut nothing leave the empty entry for the purger, also after the file is gone. Read, and the author's tests.
   - Reads past the size, drain answers, orphans, the export check, `metadata disks` and the restore's free: right, read. `metadata disks` skips an entry that does not decode without a word, as the author says.
   - No replicated apply step decodes an entry, so replicas of two versions do not diverge. Read.
2. **The start again.** It ends. 50 laps in a row, each paid for by another node's cut and write, then the call finishes, for a write, a truncate up and an fallocate. Run.
   Alone it can't repeat: with no chunk past the size there is nothing to look at. A write keeps its bytes, its lock is let go, and its growth is counted once. Run.
   It goes the way of a settle whose check failed, so an append keeps the offset it took. Read.
3. **The removal.** A truncate or an unlink's free that commits between the read and the removal keeps its entry, which is then punched whole; with the check planted out it is lost. A leader cut off during its removal changes nothing, and the next one reads the entry anew. Run.
   An entry of the same bytes put again names no space, so removing it frees nothing and loses nothing. Read.
4. **`OwnGapReadsZeros`.** See finding 1. With #509's rule out, `neg-read-past-purge` fails as it should, and so does each half of the property I tried with two writes.
5. **The model rule.** `ci-settle-empty` reaches the state (a trap invariant fails in 7 s), as do `ci-settle-cut` and `ci-held-cut`. `neg-settle-empty` fails `EntriesNameSpace`.
6. **Operator texts.** True as far as read: `EIO`, the wait, the delete and the volume's delete match the code. `purge.unread` is not required in the schema, and readers use `json.Unmarshal`, which ignores unknown fields.

## Each new test against its line

| Line changed | Result |
| --- | --- |
| `FS.Settle` without its guard | `TestEveryPurgeEntryPutCanBeRead`, `TestASettleOfAFileWithNoChunkPastItsSizePutsNoEntry` fail; the fsclient test passes (finding 4) |
| `DecodePurge` refuses an empty settle | `TestAFileWithAnEntryThatNamesNoSpaceIsNotStuck`, `TestAnEntryThatNamesNoSpaceLeavesTheList` fail |
| `DecodePurge` takes any empty entry | `TestAnEntryThatCannotBeReadStaysAndIsNamed`, `FuzzDecodeFSValues` fail |
| the purger does not remember an unread entry, or mixes both kinds | `TestAnEntryThatCannotBeReadStaysAndIsNamed` fails |
| `held` leaves the unread one out | `TestStatusFlagsAPurgerThatIsMissingOrHoldsEntriesTooLong` fails |
| `facts.go` leaves `Pending` as it was | nothing I ran fails (finding 5) |

`TestAFileWithAnEntryThatNamesNoSpaceIsCutAndFreed` was not seen to fail: it hands its entries over decoded, so the old decoder does not fail it. I tried no other change against it.

## Checks, on c53d743f3

First fresh seed, drawn: 281478518. 4 CPUs shared by all of it, load 8 to 10, so the times are long.

| Check | Result |
| --- | --- |
| `internal/meta`, `internal/ops`, `internal/fsclient`, `internal/node` whole, in shards | pass; longest shards 88 s, 2 s, 708 s, 332 s |
| The four truncate runs, 300 fresh seeds each | pass, up to 995 s a shard |
| Eight meta runs (purges, resent and replayed calls, the oracle, elections, the protocol fuzzer, orphans, reads), 300 fresh each | pass, up to 228 s |
| Purge and recall recordings, seeds 0 to 39 and the scripted | 487 of 489 pass, 4,303 s; the two are the known `recall-truncate-19-3` and `recall-truncate-25-2` |
| The same, 20 fresh seeds | 251 of 251 pass, 1,285 s |
| All 43 negative configurations of purge | fail as they must |
| 24 ci configurations of purge | pass, 17 to 2,274 s with 1 worker, which says nothing about the budgets |
| `FuzzDecodeFSValues`, 120 s | passes |
| `scripts/lint.sh`, `pool_room_test.go` formatted, `MODEL_GATE_BASE` at the base | passes, 347 s |

The runs do reach the new step: `ErrSettled` came up 7 times in 60 fresh seeds of each of the four truncate runs, and twice in the purge recordings of seeds 0 to 59.

## Not checked

- 12 ci configurations of purge were not run, as they can't reach a settle after a cut: 11 replace `Looks` with `NoLooks`, and `ci-grow` has no truncate. One more with `NoLooks`, `ci-hole`, and `ci-skip-settles` were run.
- `deep` and `heavy` configurations, the conformance plants, `pathcost`, `fault-cost`, real kernels, and a rolling upgrade with a node of the old version.
- #519 was not looked at.
