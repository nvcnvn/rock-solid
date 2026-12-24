READY: #520 is a check that is too short, not a bug of the product. Nothing here keeps base-stack4-d from landing.

Branch `cloud/laterefill-c`: one commit (3d0f9321d, "Fixes #520") on `cloud/base-stack4-d`, then this report. Not to land: `cloud/laterefill`, an early report alone, and `cloud/laterefill-b`, the same tree
whose commit message and report say too much of main. The checks ran on that tree. No mailbox note was found.
No product code changes.

# For you to decide

**An acknowledged write can stay unfound though a member holds it whole. On main too, not fixed, no issue filed.** The primary reads the write from the disk the PG left, its interval ends before the copy reaches the
other member, and then that disk is lost or cut off. The late copy maps, so the primary's disk holds the write whole, but it is still listed for the chunk and no interval takes it as a source. Reads answer status 5
(unfound) through three more intervals, a restart and a change of primary. A give-up brought the write back. No wrong bytes. It is the order `source-cut-off` of the new test, which expects unfound today.

# Question 1: can the late refill map old or wrong bytes? No

- **What it holds.** The read names the kept version, and the disk answers with exactly that version whole or with nothing.
- **When it maps.** Only if the next decision keeps that version or a later one of the same interval. Else it is dropped, as after a give-up.
- **What it can cover.** That decision lists the primary's disk again. It serves nothing until its own refill, and no write of the interval is ordered before that.

| Proof | Result |
| --- | --- |
| 13 orders on a cluster: the primary restarts before or after the map, or stays; it is down for a write; another primary writes; the source restarts, loses the write, is cut off, or comes back and is written to; three intervals; a give-up, with and without a restart | No read of old bytes, here and on main (3dda5db5e) |
| The same with a source that missed the write and `sourceUnproven` planted | Old bytes are read, so the test can fail. Not on main: this part cannot be set up there, as main's table has forgotten disk 3 by then |
| `ci-former-copy`: the late copy in the model, at the next decision and at a restart | 176,554 states, no rule broken |

**25d5a8150 is not the cause, but it widens the way there.** The gap in the spec is on main as well. That commit has tables name a disk the PG left for longer, so more intervals read one.

# Cause and fix

`CopyMaps` in `epoch.tla` and `OwnRecovery` in `trace_epoch.tla` took only an up member of the old interval as the source of a copy that maps late. Disk 3 was read as a disk the PG had left. A member down for a full log
had the same gap (read, not run).

The trace now has a line where a disk served a recovery read, and the spec judges a disk outside the interval there. What stays refused:

- `scripted-late-refill-unproven`, a source that missed the last write: refused at its `fullread` line, before the late map.
- The late map itself: with a passing trace's read moved to after the source's format, or taken out, the copy's line is refused. Done by hand, no test kept.
- `neg-former-copy-unproven`: breaks `ReadsAcked`.

# Checks

| Check | Result | Time |
| --- | --- | --- |
| `resend-78553200` | passes, 1,545 lines | 19 s |
| `scripts/lint.sh`, `MODEL_GATE_BASE` at the base | pass | 3 min |
| Whole `internal/chunkstore` (one core), `tools` | pass | 69 min, 19 s |
| Conformance, seeds 0 to 39, with every scripted chunkstore trace | 89 of 89 pass | about 27 min |
| Resending run, 100 fresh seeds from 660338195 | 100 pass, **but none reads a disk outside its interval** | about 35 min |
| So: 1,500 more from 8741194316, only those that do | 3 do; 2 pass, `resend-8741195228` is refused | 25 min |
| `conform.sh plants slow`, `sourceUnproven` | both traces caught | - |
| TLC epoch, 58 ci and negative configurations: all negatives with "late" or "formers" plans, the ci ones for former disks and unfound chunks, and those of at most 210 s | all as they should | 1 worker each |

- **`resend-8741195228` is refused on the base too, at another line** (`fullread`, line 1355; 1350 on the base). It is #406's case: the disk left holds a later write gated over the kept one. With `cloud/rejected2-d` merged it passes.
  Until that lands, about 1 seed in 1,500 of this run can go red so. Replay: `FIRST=8741195228 COUNT=1 RUN=TestConformResendSeeds scripts/conform.sh`.
- None of the fresh seeds takes the late step itself; `resend-78553200` and the three scripted traces do.

# Meeting `cloud/rejected2-d`

I merged the two in a scratch tree, not pushed: `resend-78553200`, `resend-8741195228` and the scripted traces of both pass. The TLC configurations were not run on it. The conflicts:

- `epoch.tla`: take theirs three times (`FormerServes` has the same name and arguments here), but in `RecoverReplay` write `CopyMaps(n, c, x, x.kept[c], m)`, with `m` for `s`.
- `epoch_unfound.tla`, `model-rules.tsv`, `model-times.tsv`: keep both sides.
- `former_late_test.go`: mine, which is the base's with a few lines more. `epochs.md`, **Sources**: keep both additions; I did not merge this one.

# Not done

- 49 ci configurations with "late" plans, over 210 s each. The new source cannot occur in them, as their plans have no former disk and no full log. On five others I compared, the count of states is the base's exactly.
- Fresh seeds of the seeded tests, `pathcost.sh --check` beyond lint's, `fault-cost.sh`: no product code changed.
