READY: conformance of the purge traces on seeds 0 to 39, the plants, lint and all 28 `ci` and 37 negative purge configurations pass. Open, none of it in the way by your rule: three importing packages not run to their end, most of the recall traces, and a conflict with checks-m's fix (last section).

# #502 on origin/cloud/base-stack2-b (cloud/purgeconform-c)

Eight commits, picked without a conflict from cloud/purgeconform-b, where they stand on base-stack-e. `models/purge` and
`tools/purgedata` are the same files on both, so the model runs and the wide seeds made on base-stack-e hold here. cloud/purgeconform is an
earlier state: drop it.

**No daemon bug was found.** Every refused trace was a gap of the spec or of the check, or, for the registry run, a client of the test that does
what a mount never does. No failure was made to pass by loosening an invariant.

## Seeds

(b) is the check reading a trace wrong, (c) a step the spec lacked. "main" and "e" are the traces of origin/main and of base-stack-e. The two differ
for all 13 seeds compared, as the client takes other steps, so one seed can have two causes.

| Seed | On | Class | Order of events | Why it is allowed |
| --- | --- | --- | --- | --- |
| truncate 109, 117 | main; e: 109 passes, 117 fails | (c) | During a truncate's drain a mount closes the file and opens it again. The owner has looked in between and waits for it no more. | freeing-space.md, "Truncate": a mount's writes and claims end with its close; its open brings the new attributes |
| truncate 128 | main | (c) | An ask of the old owner reaches a mount before it re-registered with the new one, and it answers. | freeing-space.md: an ask can come after its drain ended |
| truncate 128 | e | (b) | A truncate up settles its gap; meanwhile a write makes the file longer, so it cuts instead. The check kept it in progress for ever. | The spec has the step (`CommitUp` of a file as long already); the check never took it |
| truncate 640108627 | both | (b) | A daemon took an open 0.75 s before its lease ran out and sent it after its session's fence, not told yet. The owner refuses it. | sessions.md, "The client limits itself": no chunk write and no `Txn` after the lease; an open is neither |
| truncate 640108618 | main | (b) | Settled by base-stack-e's own change of `purgedata`. | |
| truncate 640108618 | e | no verdict | TLC tried 2^17 sets of chunks for one entry. | Only the set the line shows can fit |
| truncate 640108625 | main; e passes | no verdict | See below. | |
| truncate 54053 (your note) | both | (b) | A crashed client's bytes, zeroed by an earlier settle, still counted as there. The next settle found the inside of a write that ends on its own last byte, for which the spec has no byte: the trace now ends before it, at line 87. | |
| registry 54044 (your note), and scan13's 122, 163, 207, 242, 276, 281, 291 | all | test client | One cause, that of my seed 775045474: the client closes a file while its re-registration is in flight. | metastore-keys.md, "The mount orders a file's registrations"; `Mount.read` parks such a release, the client did not |
| truncate 775045447 (found here) | e | (b) | A settle's `Txn`, which names nobody, was taken for another node's commit to the same size. | |
| truncate 775045671 (found here) | e | (b) | Two sessions are fenced. One's truncate up looked at its gap before the other's write landed in it, and commits after. Only the wrong order was tried, which broke `ExtensionNeverExposes`. | freeing-space.md, "A client that dies may leave bytes under another's mark" |

Why no invariant is at risk from the two (c) steps: `DrainStepsHold`, `NeverDeletesNewer` and `ExtensionNeverExposes` hold in the four `ci`
configurations that take a drain step by step. The new rule has its negative, `neg-drain-forgets-waiter`, its plant `forgetsWaiter`, a test and a
scripted trace, which is refused under the plant.

**640108625.** One node had ten acknowledged writes when its own truncate covered them. The spec commits each alone, each commit makes the
others read the attributes again, and TLC tried every order. The order does not change what they leave, so the check now takes them as they
were sent. It passes in 44 s.

**Traces cut short.** The check ends a trace before a settle whose bytes the spec has no object for. Of 300 random truncate traces base-stack-e
cut 73, main's `purgedata` cuts 45 of the same, and now 13 are cut, at 8 % to 86 % of their records. I did not get below that: a write of the
spec is its last byte alone.

## Wide seeds (on base-stack-e, first seed 775045413, drawn at random)

| Run | Seeds | Result |
| --- | --- | --- |
| truncate | 300 | 300 pass; two failed first, 447 and 671 above |
| purge run | 300 | 300 pass |
| registry | 300 | 300 pass; one failed first, 474, the test client |
| recall mixed and truncate | 100 each | all 200 runs keep their invariants; **only 31 of their 799 traces were checked**, all pass. Stopped when your note moved the base |

On base-stack2-b: seeds 0 to 39 of the three runs and the six scripted traces, 126 traces, all pass, truncate 35 and 39 among them.
The seeds in the table above were not run again on it.

## Checks on this branch

| Check | Result | Time |
| --- | --- | --- |
| `scripts/lint.sh`, MODEL_GATE_BASE=origin/cloud/base-stack2-b | pass | 235 s |
| `scripts/conform.sh plants purge`, 10 seeds | 17 of 17 plants caught, 36 of 36 unplanted traces pass | 493 s |
| `scripts/conform.sh plants recall` (on base-stack-e) | 14 of 14 caught | 135 s |
| `internal/meta` whole (on base-stack-e) | pass | 186 s |
| `cmd/rock-solid`, `csi`, `frontend/fuse`, `loop/looptest`, `loop/nettest`, `tools/recalldata`, `tools/purgedata` (on base-stack-e) | pass | |
| `internal/chunkstore`, `internal/fsclient`, `internal/node` whole | **not finished**: I stopped them, on a machine shared with the traces they ran past 35 and 20 minutes. Outside tests only a planted flag of `internal/meta` changed | |

## Models

- All 28 `ci` configurations pass and all 37 negative ones stop at the property they name, with the `purge.tla` of this branch.
- Four take a drain in steps, which is what changed: `ci-drain` (13.6 million states, 725 s with 4 workers), `ci-drain-held` (15.9 million, 2,166 s
  beside other runs), `ci-drain-owner` (32 s), `ci-held-owner` (49 s). The slowest of the others alone on this machine: `ci-fence` 1,401 s,
  `ci-settle-cut` 1,366 s, `ci-list` 1,070 s. A hosted runner has 2,000 s for each. The change cannot reach those others: only `DrainStart` makes a drain or an ask, and it
  needs `DrainInSteps`.
- These passes are this machine's. `lane.py ready` and `ship` want them from the hosted runners, which my brief does not let me start.
- `ci-drain` and `ci-drain-held` cost more than before, by how much I did not measure: `scripts/model-times.tsv` has 83 and 150 s for them on
  the M4 Pro, and wants new times. `ci-drain-owner` has 357,398 states, 329,906 before. The deep ones were not run.

## Time, and how many random seeds a night

Processor time on this machine, as `conform.sh` runs it. A truncate seed takes about 8 s to run and 23 s to check, a purge run 15 s, a registry seed 8 s.

| Seeds | Truncate run alone | All three runs | All three, `JOBS=4` |
| --- | --- | --- | --- |
| 10 | 5 min | 9 min | about 3 min |
| 30 | 16 min | 28 min | about 8 min |
| 100 | 52 min | 92 min | about 25 min |

These are worked out from samples of 5 traces a run, not from three timed runs.

- **Proposal: 100 random truncate seeds and 30 of each other run every night**, about 20 minutes with 4 jobs, reported by themselves so that a
  new finding does not turn the fixed window red. Ten would have shown #502 (3 of 10 failed); 100 find a cause that 3 % of seeds have in 95 nights of 100.
- **The nightly may run out of time.** `conform-part.sh` has checked the purge runs on seeds 0 to 299 since 854410d4 (23 December), but no nightly
  has run with them yet: the last, 51399028656, was on an older commit. Its sweep took 3 h 32 min of the 5 h 20 min it has, and 900 purge
  traces add about 70 to 90 minutes here, on a machine I cannot compare with the SYS-2.
- That nightly failed on seeds of other runs, which I did not look into: primaries-123, resend-123, resend-277, recall-mixed-190, recall-truncate-48-3.

## Still open

- **cloud/checks-m's fix 965875d6 (truncate 54029) conflicts with this branch** in `trace_purge.tla`, at `Between`. Keep both: merged by hand, 54029
  passes. Without it, 54029 still fails here.
- The three packages not finished, `internal/meta` whole on this base (it passed on base-stack-e), and the recall traces.
- I ran past the four hours, by two, for the last 15 `ci` configurations alone, as your note made them the condition.
- Notes found: three, all followed. No notification was sent. staleattr2 is left out.
