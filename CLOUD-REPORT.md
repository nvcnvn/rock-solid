PASSED

Checks of cloud/base-tests9 at b93ecb518, seven commits above 7d0285cb1, on 2026-12-23 and 24 (UTC), 4 CPUs and 15 GB. No check found a failure the branch brings. The look found
that the new trace check can still accept a wrong listing in two cases; neither is a fault of the product, and the check at 7d0285cb1 was no stricter.

| Check | Result | Count | Time |
| --- | --- | --- | --- |
| 1. `MODEL_GATE_BASE=7d0285cb1 scripts/lint.sh` | passed; govulncheck skipped, its host is refused here | | 119 s |
| 2. internal/chunkstore whole | passed | 1,129 pass, 8 skip | 2,572 s |
| 2. internal/raftshard, internal/trace, tools/tracedata, tools/votersdata | passed | 207, 30, 26, 13 pass | 64 s |
| 2. the 24 other packages that import them, some only in turn | passed | internal/node 153, internal/fsclient 722, internal/meta 702 pass | 3,219 s |
| 3. `scripts/conform.sh`, COUNT=5, all models | passed | 121 traces, the scripted ones among them | 1,854 s |
| 3. `scripts/conform.sh plants rest`, COUNT=10 | passed | | 1,186 s |
| 3. `plants resend`, COUNT=10 | passed | | 1,211 s |
| 3. `plants slow`, COUNT=10: scripted, voter, lease, recall and purge plants too | passed | listImageHolder rejected at line 23 of 31 | 1,721 s |
| 4. the 6 configurations with TornLists = TRUE that are `ci` or `neg`, and neg-unfound-disproved | passed | ci-sources-torn 9,875 states; neg-give-way-unclean breaks PrimarySource | 1,228 s |
| 4. other epoch configurations, the shortest first | passed | 105 | 2 h, the limit |
| 5. seeds of internal/raftshard | passed | 7 tests | 1,121 s |
| 5. seeds of internal/chunkstore | passed | 51 tests | 5,094 s |

Several checks ran at once, so the times are longer than each alone.

## What was not covered
- 203 of the 315 `ci` and `neg` epoch configurations did not run: the longer ones, and 21 with no row in scripts/model-times.tsv. Every configuration has the constant TornLists; those with FALSE do not reach the
  changed TornSets, so only the ones with TRUE were taken as touched. deep-tears, the one `deep` configuration with TRUE, did not run.
- Of the skipped chunkstore tests three need ROCKSOLID_LONG_SIM (one of them ran in the seeds), two need CONFORM_DIR (they ran in the plants), and
  TestAVersionWholeOnAFormerDiskAloneGivesWayToAMembersLaterOne is skipped for #337, before this branch too.

## The one non-zero exit
`COUNT=2 scripts/conform.sh plants rest` exited 1: "oldReport: fired on 2 seeds and rejected on none". Not the branch: at 7d0285cb1 seeds 0 to 9 give the same verdict seed by seed, and over the script's own 10 seeds
oldReport is rejected on 6 at both commits. Two seeds were too few. Replay: `COUNT=10 PLANTS=oldReport scripts/conform.sh plants rest`.

## The look: the index version a trace names (Mapped, 197c2d9b1)
A plant of my own fails conformance, as it should: a decision that lists a member holding the kept version clean is rejected at its peer line, line 18 of 39 of scripted-primary-change.

Can the traced value be right while the index is wrong? Yes, and conformance then accepts that peer line. noteMapped reads the same index entry the store acts on, so it says what the index claims. With mapOnReplay, in the
run of TestReplayRollbackPlantsLoseX up to its first decision, the index maps the unacknowledged write it should hold back, no Mapped is recorded as the index holds all it logged, and all 27 lines pass. The run
then cannot read an acknowledged write. If the trace goes on past the loss, the next decision is rejected, at line 36 of 56. The same at 7d0285cb1.

Can the traced value be wrong while the index is right? Yes, in two ways:
- **No record reads as "maps everything".** tools/tracedata/peer.go takes the newest logged version when there is no Mapped, the value that loosens the check. With the record left out, the branch's own planted trace
  (scripted-gated-image-listed) passes all 31 lines, as its commit message says it did before.
- **The last answer wins, not the one decided on.** The value is stored by disk, chunk and interval as the disk answers, and read at the decision. A second answer before the decision replaces the first one's value, and a second
  that needs no record leaves the first one's. Shown by feeding tracedata such records; in the unplanted traces no disk gave two values for one interval. One planted run (peerInOldInterval, seed 9) did.
A value that is too low did no harm in the one trace tried.

The exemption the value guards looks unneeded: with that line of ListsMatch in trace_epoch.tla made FALSE, all 27 scripted epoch traces, primary-change seeds 0 to 9 and the 3 fixed ones, and resend seeds 0 to 9 pass, and both wrong traces
above are rejected (line 23 of 31, line 18 of 27). Dropping it would be stricter than guarding it, if wider seeds agree. This is a suggestion, not tried further.

98bbb4e8f and 3a94736b4 were checked by their own tests, plants and models, all of which pass; no trace check of theirs reads Mapped.
