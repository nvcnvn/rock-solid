READY: #520 is a check that was too short, not a bug of the product. Next to it I found a bug of the product, older than this commit, which `cloud/refill524` fixes.

Branch `cloud/refill524-part1`: one commit on `cloud/base-batch1225x`, "models/epoch, tracedata: a refill read from a disk the group left may map after the next interval activated"
("Fixes #520"), then this report. It is 3d0f9321d of `cloud/laterefill-c`, brought over. **No product code changes.** It can land without part 2 (`cloud/refill524`). No mailbox note was found.

# Cause, in plain words

The conformance check refused a run that is right. A primary reads the kept version from a disk its placement group (PG) left, and its own copy of that read may map only after
the next interval decided. The spec's step for that took only an up member as the source. Now a trace has a line where the disk served the read, and the spec judges the disk there.
Why such a copy can never hold old bytes is in the commit message and in the report of `cloud/laterefill-c`.

# What the merge took

| File | Resolution |
| --- | --- |
| `epoch.tla`, `FormerServes` | the base's, with its table argument (`KnowsChoice`) and #406's case. The new `LeftServes` passes the primary's table |
| `epoch.tla`, `RecoverReplay` | the base's, with `CopyMaps(n, c, x, x.kept[c], m)` |
| `trace_epoch.tla`, `recovered` | `~Relayed(l) /\` stays the first condition |
| `epoch_unfound.tla`, `epochs.md`, `model-rules.tsv`, `model-times.tsv` | both sides |
| `former_over_test.go` | the order `given-up-and-restarted` waits for disk 2's refill before it restarts disk 1. On this base disk 1 meets its lost record again at every start, so its copy counts no more, and without the wait the chunk is unfound until one more give-up, as `give-up.md` says |

# How a late map meets a chosen copy after a give-up (#405, #419)

**While the primary runs, never.** It ends its gated copy as it takes the give-up, before it answers the next peering, so no choice is made beside a copy held back:
- Its own copy is at the same version, in doubt: the late copy maps, and is what the choice sees. Run: `TestAGiveUpBesideARefillOfTheVersionInDoubtTakesTheRefill` on `cloud/refill524`, which passes with
  the old behaviour planted too.
- Its own copy is older: the late copy is dropped. Run: the orders `given-up` and `given-up-and-restarted`.

**After a restart it does, and that is a bug of the product, older than this commit.** The drop is in memory alone. The log still holds the copy, and the next restart maps it under whatever was written since
the choice. Run on this tree's code: give the chunk up, write block 1, restart disk 1. Block 0 then reads 8 with disk 1 leading and 7 with disk 2, both with status OK, and nobody wrote it. It needs a
give-up from a report sent before the refill landed, and a restart before the next checkpoint. The fix is in `cloud/refill524`, with its test and a negative configuration.
**This commit's spec does not show it**: `KnowsChoice` is asked of the newest table there, so no late copy is taken after a give-up. `cloud/refill524` asks it of the table the read was made under.

# Checks

They ran on this tree, on 4 CPUs shared with part 2's runs, so the times are long.

| Check | Result | Time |
| --- | --- | --- |
| `resend-78553200`, and `FIRST=8741195228 COUNT=1 RUN=TestConformResendSeeds scripts/conform.sh` | **both pass** (1,395 and 1,460 lines) | 14 s each |
| `scripts/lint.sh`, `MODEL_GATE_BASE` at the base | pass | under 15 min |
| Conformance, resending run, seeds 0 to 39 | 40 of 40 | 23 min |
| Conformance, `TestConformSweepSeeds` and `TestConformReplacementSeeds`, seeds 0 to 39 | 123 of 123 traces | 13 min |
| The same three runs, 10 fresh seeds from 38633821 | 43 of 43 traces | 12 min |
| Every scripted conformance trace | 65 of 65 | 23 min |
| The changed tests and those beside them in `internal/chunkstore`; `tools/...` | pass | 1 min, 26 s |
| TLC, 33 epoch configurations | all as they should: `ci-former-copy` 176,554 states (249 s), as on the old base; `neg-former-copy-unproven` breaks `ReadsAcked` (82 s) | 1 worker each |

The 33: the two new ones; every negative whose plan has "late"; the configurations with a disk the PG left, but not `ci-former-stale`, `ci-former-lost`, `ci-former-unproven`, `neg-former-forgotten`,
`neg-former-late-report`, `neg-former-lost-*` and `neg-former-no-source`; the full-disk ones of a give-up; and `ci-replay-keeps-later-list`, `ci-twice-back`, `ci-refills-together`, `ci-held`, `ci-recovery-dropped`,
`ci-moves`, `ci-giveup-two-chunks`.

# Not done

- The other ci configurations with "late" plans, about 70, hours of work on 4 CPUs. Their plans have neither a disk the PG left nor a full log, so the new source cannot occur in them.
- The whole `internal/chunkstore` suite and fresh seeds of the seeded tests on this tree: no product code changed. Both ran, or run, on part 2's tree.
- `fault-cost.sh`: no product code changed. `pathcost.sh --check` ran in lint.
