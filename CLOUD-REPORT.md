READY: none of the runs these commits now allow is a wrong one. Two traces the check still refuses are the base's; one, `recall-mixed-26-2`, sits in the gate's window and will turn a gate red.

Branch `cloud/rejected2-d`: the eight commits reviewed and one new, on `cloud/base-stack4-b` (2ac1d584); its last four commits are this report alone. Earlier states, not to land: `cloud/rejected2`, `-b`, `-c` (on base-stack-h).
Mailbox: the notes of 11:00, 13:45 and 13:53 were found and followed. 7d0285cb1 is on main already, so it is not among the commits.

# For you to decide

1. **`recall-mixed-26-2` is refused on base-stack4-b alone**, with the same recording byte for byte: `ExtensionNeverExposes` broken by line 139, a commit. On base-stack-h
   seed 26 passes, as its run differs there. `recall-mixed-78553215-4` (first seed 78553144) is refused the same way on base-stack-h; I did not run it here.
   In both, a client asks for a settle of a dead client's bytes, clients answer its drain, and a commit then grows the file past them. The recall trace check has no step that
   frees those bytes, so I think the check is short, not the code; I did not prove it.
2. **`resend-78553200` is refused on base-stack4-b alone** (same recording): line 1338, a primary's own refill of interval 10 mapped after interval 11 activated. Its source, disk 3, is no
   member of interval 11. The step reads the source as it is when the refill maps. Cause not settled.
3. **An acknowledged write can stay unfound though a disk holds it whole. Older than these commits, not fixed.** The old primary holds write 2 gated over the acknowledged write 1, as in #406,
   and restarts. Replay gates write 1 too, and `gatedImage` serves a gated version only when it is the newest logged. The spec agrees with the code, so no trace shows it.
   Proof: restart disk `old` before the heal in `TestAFormerServesTheVersionItMapsUnderAGatedOne`, and the read answers status 5 (unfound). In the spec, `ci-former-under-gated` breaks
   `PrimarySource` at 24 steps once disk 3 may restart and one more fault is allowed. That configuration forbids the restart; its comment and `epochs.md` now say why.
   A fix would have the store lay the gated versions up to the one asked for, and `FormerServes` the same: a protocol change, so I left it to you.

# Per commit

| Commit | What it now takes; is a wrong run among it? | What is still refused, as tried |
| --- | --- | --- |
| 00647c16 (254a504c4), 33e205e9 (1f13d4929, a pure move) | An answer that arrives between its node's crash and the next table counts as sent before the crash. None: a node with no table answers nothing. An answer later than that is still dated after the crash, which can only refuse too much. | See "An answer in flight" below |
| 267d17b9 (ce877ff95) | A disk the group left serves the version it maps under later ones. None. | See "Can the later version be acknowledged" below |
| 3e6f0f7a (de1cd04f2) | A release goes on once the commit in flight left nothing to store | Hand-written traces, each refused at the free: the late write made by a process that took the lock (before or after the answer), the holder's own write after the commit was sent, a free before the answer. The first is now the plant `freesUnderPeer`. |
| 60c248d6 (d4047135f) | A node's own truncate holds its size until its drain or a commit's answer | A truncate that compares the claim after the drain, or after a commit; a settle's ask that cuts (new plant `settleCuts`) |
| 9d96fe38 (cf918c700) | Only the record. `releasing` is read by `trace.go`, and in `carry` to write one record; nothing else changes with no trace on. | - |
| 10f712c1 (29a581118) | A restart brings back a refill a later decision dropped, the listing kept. None. | With the listing lost, a real cluster reads the second of three acknowledged writes; the new test and the trace check both refuse it |

**Can the later version be acknowledged? Yes, and it is then the one served.** A member that restarted, or rebuilt its index (what a failed index write leads to), holds an acknowledged write
gated. An old primary can also leave before it hears its members, and the next one keeps the write. Peering then keeps the later version, and the read names it.
`TestAFormerNeverServesWhatItMapsUnderAKeptWrite` takes the three cases on a cluster: the client reads the later write. With `formerGatedNoSource` and `sourceUnproven` it reads the old bytes, or zeros.
The trace does not say which version a former's answer carried, so the trace check cannot see that bug; the two checks at the primary and this test do. That was so before.

**"Serves nothing until refilled"** is `Index.decide` (`index.go`), which lists the chunk again as replay reaches the later decision, after the refill's entry; `recovered` (`index_listed.go`) keeps a later
listing when the entries come in the other order. With the first skipped for a refilled chunk, the new `TestConformScriptedReplayedRefill` fails; I did not look for an older test that would. Its trace is the scripted one the first report lacked: the spec without the step refuses it.

**An answer in flight** as its disk restarts, by reading and by the plants: activation: the restarted disk refuses a list made for its earlier run (`listPastRestart`, `writePastRestart`). Sources: a read is checked for the kept version
(`sourceUnproven`). Give-up: the answer only adds candidates; one no disk holds any more is kept unfound, not lost. I wrote no new test for the give-up.

**A stat after a lock hand-over** shows the other node's size if every write was made under the lock: the release left no claim (`TestALockHandsOverATruncatesSize`; `freesFirst` fails it).
If a node wrote and truncated under **no** lock, then takes the lock, its stat shows its own old size until it drains, 150 where the file has 40. Nothing can store that size. It is the window `cache-coherence.md` leaves open for truncates; the code did so before.

# The rebase

- Conflicts: `replica.go` (its plants moved to `replica_plants.go`), `epochs.md` (Sources, both texts), `epoch_unfound.tla`, `model-rules.tsv`, `model-times.tsv` (rows of both). Your new times are kept; `ci-replay-keeps-later-list` is an estimate, 139 s.
- The recall rules hold together: a new scripted trace answers a settle's ask between the two truncates (1d0ea7fd0's rule and d4047135f's in one run) and passes; the same trace as if that ask had cut is refused.
- With #498: every former-disk configuration of both lanes passes on the merged spec.
- New commit b8530336: `SEED=n scripts/conform.sh` replays one seed of the nightly; the hint `conform-part.sh` prints names it.

# Checks

On the final tip unless said; four CPUs shared, so times are high.

| Check | Result | Time |
| --- | --- | --- |
| `scripts/lint.sh`, `MODEL_GATE_BASE` at the base | pass, govulncheck too | 6 min |
| Whole `chunkstore`, `fsclient`, `node`, `meta`, `sim`, `tools` | pass | 46, 25, 13, 3 min, seconds |
| Conformance, seeds 0 to 39: epoch and its scripted traces, with resend-123, -277, -543, -561, -616, primaries-123, -342 | 121 pass | 85 min |
| The same: recall, with mixed-190, -267, truncate-48, -307 | 338 pass, `recall-mixed-26-2` refused, as on the base | 72 min |
| The same: voters, lease, purge, whose checks these commits leave alone | pass, on base-stack-h only | - |
| Fresh, first seed 78553144: resend | 99 of 100 pass, `resend-78553200` refused, as on the base | 67 min |
| Fresh: primaries | 90 of 100 checked, all pass; all 100 on base-stack-h | - |
| Fresh: recall-mixed | on base-stack-h only: all but `recall-mixed-78553215-4` pass | - |
| Fresh: recall-truncate | on base-stack-h only and not all: 111 checked, all pass, then at least 170 more in a run I stopped at the rebase, with no result kept | - |
| TLC epoch: the 25 ci and negative configurations with former disks, unfound chunks or the late replay | all as they should | 15 to 1,343 s |
| TLC recall: the 35 ci and negative configurations with truncates or split commits | all as they should; run on base-stack-h, `models/recall` is the same file here, but `ci-lock-peers` ran here | 2 to 1,564 s |
| `conform.sh plants recall`, `rest1`, `rest2`, seeds 0 to 9 | pass; all 16 recall plants caught | 1, 19, about 12 min |
| `plants slow` | the epoch, scripted, voter and lease plants done with no failure; stopped in the purge plants | 24 min |
| `plants resend` | stopped at seed 4: 40 of 80 traces, no summary | - |
| Seeded tests, 100 seeds each, first seed 668696482 | 20 chunkstore tests on base-stack-h, 4 here (3 of them the same); no failure | - |

# Not done

- `deep-unfound-disproved`: the disk was full when it started, and no two hours were left after the rebase.
- The other 53 of the 74 seeded tests, all 23 of `internal/node` among them. The whole package tests ran their own seeds.
- `plants resend` to its end. The resend table's rules are not touched here.
- `TestTheAdversaryCatchesAReadPastAWrite` fails on base-stack-h (no seed from 957 to 1158) and passes on `origin/main` and here. Only of interest if base-stack-h lands alone.
