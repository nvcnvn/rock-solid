READY: findings 1 to 6 are done and nothing of this branch fails. The base itself fails lint: `internal/meta/ctlhost.go` has 1,001 lines (`scripts/sizes.sh`).

Branch `cloud/resendmodel2-b`: nine commits on `cloud/base-stack2` (63ff59e7), then commits of this file alone. `cloud/resendmodel2` is an earlier state without the last commit.
A note of the coordinator's was in the mailbox (10:21 UTC), on purge traces; it was followed, see Conformance.

## The commits
| Commit | What |
|---|---|
| dc14c7ef, 3d8044ab, 8908df5b, 1602b88d | the four, rebased; the first has finding 1's constant in all ten `sessions_bye` configurations |
| a6f438e1 | `scripts/cfg-constants.sh`, run by lint, and its test |
| b9b47c62 | finding 2's fix, rule, negative and tests; finding 6's test |
| b4ea11a5 | finding 4's negative |
| 6536c99d | the notes of findings 3 and 5 |
| a05ef776 | the smaller `deep-late-commit` |

**The rebase** had one conflict, `docs/design/file-frontend.md` in the second commit: the base moved that paragraph to `namespace-operations.md`, so the commit's one changed clause went there.
Git merged the rest, `locks.go`'s `interrupt` among it; `git range-diff` shows no other change.

## The findings
1. **Done.** No check in `scripts/` saw the class, so there is a new one: awk, no Python or Java, 0.1 s over every model. On 4ec8310d it names the ten configurations and nothing else.
2. **Fixed at the cause** (`internal/fsclient/nodes.go`, `readLeft` and `tookLeft`). After a record answers a truncate, or an open with O_CREAT and O_TRUNC, sent again, the daemon reads the purge
   entry beside the attributes. While a cut's entry is there, it ends the claims that the entry's drain would end, by the drain's own test. It need not know whose record answered, so one rule covers both calls, the open that is on main too.
   A fallocate cuts nothing and is left as it was. Cost: one more read for a call answered so, none for any other.
   The review's two tests fail before, for both calls, and pass after; each now runs planted too (`replayShowsCut`). In the spec: `ReplayedCutShown`, checked by `ReturnedCutIsSeen`, which covers live answers as well.
   A write in flight when the cut returned may still show for a moment, as after any truncate; `purge_resend.tla` says so.
3. **Corrected** in `sessions_txn.tla`. I left the code alone: such a raise moves no size, and the program was promised nothing without `msync`.
4. **Done:** `recall/neg-landed-read`, 10 s on 2 workers. It is the review's configuration held to Tier 1. Its row says `none`: the file client keeps no buffer past its flush, so no plant can break the rule.
5. **Corrected** in `recall.tla`, with a test of the three cases (`TestTheNextHolderLooksBeforeItShowsOrExtends`).
6. **Kept** as `TestATruncateSentOnceAndAnsweredByItsRecordEndsEarlierWrites`.

I disagree with none of the findings.

## deep-late-commit
Only it has a commit in flight at its node's fence beside a truncate and the cache modes: `ci-late-commit` has no cache modes, `deep-lock-peers-fence` no truncate (read from the configurations). Two constraints leave out what leads to no such commit.
- With `ci-late-commit`, where both forms end: 3,516,966 states become 915,022 (26%). With one take of the lock, 1,334,092 become 361,422 (27%), and both forms have the same 53,584 states with a late commit in flight or landed.
- **Estimate, not a run:** some 400 M states generated, 5,000 to 6,000 s where the old one ran out. It takes the Tier 1 ratio for the cache modes. Here the new form ran 2 minutes, with no error.
- **Given up:** a fence with no commit in flight beside the lock, a truncate and the cache modes, all four at once. No other configuration has that; any three of them have one.

## Checks
| Check | Result |
|---|---|
| lint, `MODEL_GATE_BASE` at the base | passes, `govulncheck` included, with `ctlhost.go` one line shorter in a scratch tree; as it stands it stops at `sizes.sh`, on the base too |
| `ci` and negative configurations of purge and recall, and those of `sessions_txn` and `sessions_bye` | all 169 pass: 63 `ci`, 106 negative |
| `internal/fsclient`, `frontend/fuse`, `meta`, `cmd/rock-solid`, `tools/...` | pass |
| `internal/node` | passes in 12 parts of its 187 tests. Whole, it was killed twice for lack of memory beside the model runs, the second time at 7.7 GB in one process |
| Fresh round, first seed 614508788 | 300 seeds of each of the 26 seeded tests of `internal/fsclient`: no failure |
| Conformance, recall and purge, seeds 0 to 39 | 443 traces pass, 2 fail, below |
| Conformance, 10 fresh seeds from 88261450 | all 108 traces pass |
| `conform.sh plants recall`, `plants purge` | pass |

- **The two failures are the base's:** `purge-truncate-35` (line 237) and `purge-truncate-39` (line 92) fail there at the same lines, with byte-identical traces. With the purge model, `tools/purgedata`, `internal/trace` and `conform.sh` of `cloud/base-delete7-c` both pass, so I changed nothing for them.
  Replay: `RUN='^TestConformPurgeTruncate$' FIRST=35 COUNT=1 scripts/conform.sh`.
- The model runs had one TLC worker each and a limit of 2,000 s, later 7,000 s, three or four side by side. So a time over 600 s here says nothing of the budget; the two new negatives took 3 s and 10 s.
- The Go, model and conformance runs were on 6536c99d; the commit after it adds two operators to `recall.tla` that only `deep-late-commit` uses.

## Where this meets other branches
- `cloud/base-delete7-c`: `purge_resend.tla` stands on its `purge.tla` as it is. There `ci-replayed-cut` passes (2,367,153 states) and both its negatives fail as they should.
- `cloud/staleattr2-b`: `setattr`'s last step, the `plants` struct, `drain`, and `purge.tla`'s notes. If its drain ends other claims than today's, `tookLeft` and `Doomed` in `purge_resend.tla` must follow.
- `cloud/latetxn3`: the `plants` struct; it moves `sendTxn` and `TxnDone` to another file; `TxnDone` is where a record's answer is told from a first one.
- `cloud/cutback` is not at GitHub, so I could not compare. By the brief it is at `setattr`, `lower` and the claims (`written`, `wctime`).

## Not checked
- No deep configuration was run to its end, the changed `deep-late-commit` and `deep-replayed-cut` included.
- The fix on a real mount: only the harness showed the fault, and only it shows the fix.
