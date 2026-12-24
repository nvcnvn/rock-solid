READY: LAND b9b47c62. No BLOCKING finding; five MINOR ones; finding 3, a test that fails there, must be settled when this branch meets `base-client10`.

Review of b9b47c62 of `cloud/resendmodel2-b`. Branch `cloud/review-resend2` adds two test files and no fix. **One test there fails on purpose:** it is the repro of finding 1.
No mailbox note was there at any look.

## The brief's six questions
1. **A claim of a write made after the cut: safe, but for finding 1.** A write past the size waits until the purge entry is read absent, so one made under the cut's ctime or later never stands beside that cut's entry (read).
   Run: every order of up to two events, 37,008, and 53,326 of the 613,248 orders of up to three. Events: this node's writes, stats and fsyncs, another node's cut or chmod, a drain with its purge, at five points of the call.
   Calls: truncate, truncate that sets the mtime too (an open with O_TRUNC of a known name), open with O_CREAT and O_TRUNC; writing through and back; either read first. No write is lost or hidden that the drain alone would keep.
   Another node's write is not among the events.
2. **A claim that should end and stays: none found beyond the documented one** (a write in flight when the call returns, which counts until the drain). An entry gone means the drain ran, as the call holds the file.
3. **The shard away:** both reads leave at once, to one shard (keys of a slot are never split), so the wait is that of the slower of two, not a second round trip.
   An error that passes is asked again without end, as before. A lasting one (fenced, malformed, too large) answers EIO for a truncate that worked, but the attributes' read already did so. Run: `TestAResentCutWaitsForBothReadsAfterItsRecord`; the retry rule is read (`mount.go`, `routed`).
4. **The same fault as `served`: yes.** Finding 1.
5. **With `base-client10`:** neither rule makes the other needless. Finding 3 and "The merge".
6. **The spec:** `ReplayedCutShown` says what the code does. Its negative fails for the reason it names: the last step answers the call from the record, with the entry pending and a write from before the cut still counted.
   I also ran `ci-replayed-cut` with one node and two truncates (613,590 states), and with one node, an unlink and a fence (1,701,423): both pass. The spec cannot show finding 1 (below).

## Findings
**1. MINOR, run. A deletion's purge entry is taken for a cut's** (`internal/fsclient/nodes.go:450`).
- **Order:** the cut and its purge are over; this node writes "abc", acknowledged. Another node removes the file. The owner counts this node's session as fenced, which the node has not heard, and frees the file between the two reads. The attributes read are the file's, the entry is its deletion's.
- **Seen:** the node's own "abc" is gone from its reads, with no error. Without the rule it is read.
- **Why MINOR:** it needs a fence the node has not heard and a free between two reads sent together. The file is deleted and every handle of that session fails EIO once the node hears.
- **Repro:** `TestADeletionsPurgeEndsNoWriteMadeAfterAResentCut`.
- **Fix, tried in a scratch tree:** when an entry is found and there is a claim to end, read the attributes once more before ending it. The deletion removes them in the Txn that puts its entry, so if they are there the entry was a cut's. The repro and the resend tests pass with it.
- **Not in the spec:** there the two reads are one step, and a node acts only while its session lives.

**2. MINOR for this commit, but `served` on `base-client10` needs an owner, run. The cause of seed 1149133001 is this same entry.**
- `cloud/keepfix12-c`'s report took it for a truncate's. With prints added: no truncate touches the file. It was unlinked, session 21's fence was acknowledged, the owner freed it, and the read, still under session 21, met the deletion's entry (from byte 0) and ended at the committed size.
- `-kept` is not needed: in the merged tree finding 1's test fails even with this commit's rule planted out, so by `served` alone.
- The seed passes if `served` ignores an entry that starts below the size held. That does not cover a file of size 0; reading the attributes again should, which I did not build for `served`.

**3. MINOR, run. A test of this commit fails once merged on `base-client10`:** `TestACutAnsweredByItsRecordIsSeenOnceItReturns`, both planted cases (`resendtruncwrite_test.go:288`). `served` already ends that read at the cut.
   Fix: with the plant, expect only the stat to be wrong.

**4. MINOR, run. Nothing held `!p.Settles`** (`nodes.go:451`): with the test for it taken out, the branch's resend tests pass. `TestASettlesPurgeEndsNoWriteMadeAfterAResentCut` now holds it. Please take it.

**5. MINOR, run. Two parts of the rule have no test of their own:** `n.wctime < n.attr.Ctime`, which by the argument in 1 only a deletion's entry makes matter, and the kernel's invalidation that `lower` sends (`nodes.go:452`). The first is worth keeping, as it is the drain's rule.

## The merge on base-client10
Done in a scratch tree, not pushed. Five files conflict: `protocol-models.md`, `disklog/plants.go`, `fsclient.go` (the `plants` struct), `model-times.tsv`, `sizes.sh`. In all but `sizes.sh` both sides stay, with the struct's `noCut` line taken from `base-client10`; for `sizes.sh` I took `base-client10`'s.
`nodes.go`, `io.go` and `purge.tla` merge by themselves.
- `served` covers reads, seeks and copies past the size, for any node's cut. It does not cover a stat or where an append lands. `tookLeft` covers those two, for a resent call. Once `tookLeft` ended the claim, `served` has nothing to look at.
- `internal/fsclient` whole, merged: finding 1's and finding 3's tests fail, nothing else.
- `purge_resend` there: `ci-replayed-cut` passes (2,367,153 states, 90 s) and both negatives fail as named.

## Checks
On the branch's tip, aee31bc5; lint with my two test files as well. 4 CPUs, side by side, so times are long.

| Check | Result |
|---|---|
| `internal/fsclient` whole, 787 tests in 3 parts | passes, 531 to 840 s |
| 300 seeds from 579761344 of each of 18 runs: truncate, crash, lapse, adoption, histories, resent calls | no failure, up to 1,949 s each |
| Recordings of 20 seeds from 669430595 | 219 pass, all 60 of purge among them; one of recall fails, below |
| `ci-replayed-cut` | passes, 2,163,787 states, 337 s with 1 worker |
| `neg-replayed-cut`, `neg-replayed-cut-shown` | fail as named, 3 to 4 s |
| `scripts/lint.sh`, `MODEL_GATE_BASE` at the branch | passes with `ctlhost.go` one line shorter in a scratch tree; that file is over its limit on the base |

- **The recall failure is the base's:** `recall-truncate-669430607-4`, no step for line 96. `base-stack2` and this commit's parent fail at the same line with a byte-identical trace. On `base-client10` the seed passes, but its trace is another one.
  Replay: `RUN='^TestConformRecallTruncate$' FIRST=669430607 COUNT=1 scripts/conform.sh`.
- **Lines changed to see a test fail:** no read for a SETATTR, or none for a CREATE: the commit's stat and append tests fail each time. The entry not looked at: `TestAReplayedResizeKeepsAWriteSince` fails. `!p.Settles`: finding 4.
- `TestAResentCutsRuleCostsNoWriteInAnyOrder` runs one event by default; `DEPTH=2` or `3` and `SHARDOF="i n"` go on. None of my changes to the rule made it fail, so it is a search, not a guard.

## Not checked
- `deep-replayed-cut`, not started.
- The rest of the three-event orders, and any on a real mount.
- Why the owner had session 21's fence acknowledged while its node still served; I only saw that it had.
- The other commits of the branch: I read their report, not each diff.
