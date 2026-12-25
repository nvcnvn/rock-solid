READY: a primary's own copy of a refill counts once its log holds it. That settles #524 and #554. `cloud/base-batch1225x` itself is red in two tests and one seed, not by this work: see "For you to decide", 1.

Branch `cloud/refill524`, on `cloud/base-batch1225x`, three commits and this report:

| Commit | What |
| --- | --- |
| d5213069e | part 1 (#520), as you reviewed it, unchanged. `cloud/refill524-part1` holds it alone |
| e263e7553 | "chunkstore, epoch: a primary's refill counts once its log holds it, whichever disk it was read from", Fixes #524 |
| 40f0d3d0f | "models/epoch, conform: a refill's copy lands before its disk answers again, and a run where it lands later is refused", Fixes #554, and your follow-ups |

I found one mailbox note, yours of 25 December on part 1. It is answered below.

# For you to decide

1. **The batch base fails what main passes**, all from 88a357763, "node: a drive is formatted only if its first 64 MiB read as zeros" (bisected, or run at that commit and its parent):
   - `TestTheTruncateRunKeepsItsInvariants`: 14 buffered flushes refused, its floor is 30.
   - `TestReviewDumpsCutLineReachesAFailureDump`: no failure dump names the cut pass.
   - `go test ./internal/chunkstore -run '^TestRotAmongFaultsIsRepairedOrTrulyLost$' -seed 622541525 -seeds.first=622541482`: "disk holds no valid superblock but is not blank".
2. **Not repaired:** a log that an older build wrote after a give-up beside a held copy still brings the copy back at its first restart on the new build. It needs a give-up from a report older than the refill
   and no checkpoint since. A repair would list the chunk where replay finds a give-up's entry older than what it mapped.
3. **Orders that changed** in part 1's test: `source-cut-off`, `source-loses-it`, `given-up` and `given-up-and-restarted` now read the last acknowledged write. They were unfound, or read the one before.

# Cause, in plain words

A primary logs its own copy of a refill, but holds it back until the other members have theirs. When the interval ended first, the disk told the next one "I lack this chunk" though its log held it whole. It was
listed, and a listed disk is never a source. A restart always mapped that copy, though. So the chunk stayed unfound (#524), and a copy that a give-up dropped in memory came back at the next restart, under
later writes, on one disk alone (#554).

**The rule.** As the table ends the interval, the store maps the copy once its records are durable, before the disk answers peering or takes a give-up (`LandCopy`). The disk then reports the chunk whole and
unlisted, and the decision needs no new case. No new message, log entry or table field.

| Must never be taken | Why it is not |
| --- | --- |
| A copy a later decision dropped | The decision comes after the copy mapped, and lists the disk like any that lacks the version it keeps |
| A copy a give-up dropped | There is none any more: the give-up finds the copy mapped and keeps it |
| A copy past a lost record | That disk restarted, and answers as any such disk. The order `the-copy-lost-too` ends unfound, not at old bytes |

# Your note

1. **"It maps only if the decision keeps that version."** Gone from `epochs.md` and `epoch.tla`. By the rule above no replay maps a copy the running disk had dropped.
2. **The guards.** I took each out of the spec and ran it:

| Taken out | Result |
| --- | --- |
| The late copy over a later listing, clearing it | `ReadsAcked` breaks in `ci-replay-keeps-later-list`; nothing in `ci-former-copy` |
| The same, keeping the listing (no `persIv` test) | `LateCopyServes` breaks in `ci-former-copy` |
| `CopyKept` | Gone. `RecoverOver` is now the planted old behaviour alone |
| `KnowsChoice`, `miss = NoMiss` and `~Unproven` in `FormerServes`; the matching ones, and `Newest` and `GatedOn`, in `FullServes` | **Nothing fails.** They stay: the store has one check for every recovery read, and `Recover` shares these definitions |
| `x.fs` loosened to any disk | **Nothing fails.** It stays as it follows the code; any disk that meets `FormerServes` holds the kept version |

   `ci-full-late` is new: the full log as a late source, 89,352 states, 171 s with one worker. A probe showed that it reaches the step.
3. `FullServes` now asks `miss = NoMiss`, so all its users do.
4. `scripted-late-refill-unproven` leaves its `fullread` line out and is refused at the copy's line. `scripted-late-refill-listed`, the old behaviour, is new and refused there too.
5. No commit or issue of mine after part 1 names the seeds as proof.
6. The image goes up to the kept version, and `conform.sh` no longer counts `RecoverOver`.

# What the later lane would make needless

A version of its own for the copy taken after a give-up makes `KnowsChoice` needless, and `ReadUnder` with it. **`LandCopy` stays needed:** #524 has no give-up in it, and without `LandCopy` a replay would still
map the dropped copy below the new version (read, not run).

# Checks

The Go suites, `fault-cost.sh` and the seeds ran on e263e7553's product code; the last commit changes only comments there.

| Check | Result | Time |
| --- | --- | --- |
| `scripts/lint.sh`, `MODEL_GATE_BASE` at the base, on 40f0d3d0f | pass, `pathcost.sh --check` in it, and no known vulnerability | under 17 min |
| All of `internal/chunkstore`, in two halves on one core each | pass | 65 and 34 min |
| The packages that import it, and `tools/...` | pass, but for the two `internal/fsclient` tests above, which fail on the base with the same numbers | 59 min |
| `scripts/fault-cost.sh` | pass, no row moved | 2 min |
| Fresh seeds from 622541482: 19 seeded tests of `chunkstore`, 3 of `node`, 1 of `fsclient`, 100 to 300 seeds each, 300 of the give-up run | pass, but for the one rot seed above, which fails on the base too | about 75 min |
| Conformance on 40f0d3d0f, the resending, sweep and replacement runs, seeds 0 to 39 | 163 of 163 traces | 30 min |
| The same, 10 fresh seeds from 38633821 | 43 of 43 traces | 9 min |
| Every scripted conformance trace, on 40f0d3d0f | 65 of 65 | 24 min |
| `conform.sh plants slow` for `sourceUnproven` and `lateCopyListed` | each caught, the late ones at the copy's line | 25 min |
| TLC on 40f0d3d0f, 61 epoch configurations, one worker each | all as they should | 4 s to 14 min each |

- The new or changed configurations: `ci-former-copy` 180,950 states (266 s), `ci-former-copy-giveup` 337,370 (622 s), `ci-full-late` 89,352 (283 s beside other runs), `neg-late-copy-listed` breaks
  `LateCopyServes` (45 s), `neg-giveup-forgets-copy` breaks `SameCopies` (58 s). Their rows in `model-times.tsv` are my estimates for the M4 Pro.
- **The new step costs no model budget.** At e263e7553, six ci configurations beside the late copy's own had exactly the state counts of part 1; `ci-replay-keeps-later-list` had 389 fewer.

**Not run:** 50 ci configurations with "late" plans, over 210 s each in `model-times.tsv` or with no time there, and `ci-former-left`, `ci-former-under-gated` and `neg-former-newest-only` again on the last commit (they
passed on e263e7553). I did not write a scripted test for a store that rebuilds its index from its log in place while it holds such a copy; it takes the replay's path (read).

# Meeting points

- `internal/disklog` is untouched, so nothing meets #337, #549 or #531.
- Files another lane may touch: `epoch.tla`, `epoch_unfound.tla`, `trace_epoch.tla`, `epochs.md` (**Sources**), `give-up.md`, `replica_recover.go`. `dropRecoveries` moved to `replica_recover_end.go`, for the size limit.
