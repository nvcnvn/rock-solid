READY: findings 1, 3, 4 and 5 of review-wait14 are fixed, and the refusals of seed 679545230 are settled: the check was too short, not the product.

Branch `cloud/waitfix14-b`, on `cloud/base-room13`: the twelve commits below, then this report. `cloud/waitfix14` is an early state without one test; not to land. No mailbox note was found, last looked at the end.

- 2594ed23e: 6708bdb9f with findings 1, 3, 4 and 5 folded in.
- 2d625337e to b1d663112: the ten commits that followed it on `cloud/base-wait14`, unchanged.
- 2244b7219: item 6, a commit of its own.

I disagree with none of the findings.

# Per finding

| Finding | What was done | The test that holds it |
| --- | --- | --- |
| 1, an answer walks the whole queue | Each made PG has a list of its own writes, those with an ID first, then those that wait, in the order asked for. All ops sit in one array without pointers. An answer looks at its own PG's list only. | `TestAnAnswerLooksOnlyAtItsOwnMadePG` counts looks at writes: at most 8 a chunk for a 100 GiB punch, and at most 8 a write beside 2,000 stopped PGs, with no allocation |
| 3, a new session forgets the made count | `Client.InheritMade`: a mount's new client takes over what the old one knew. So do a device's purger clients, and its sweeper client, which had the same gap. | `TestAClientKeepsWhatTheOneItReplacesKnewOfTheMadePGs`, `TestAMountsNewSessionKeepsWhatItKnewOfASplitPool`, `TestADevicesNextChunkClientKeepsWhatTheLastKnewOfASplitPool` |
| 4, three lines with no test | The review's three tests, in `client_made_test.go`. Two more for the lists: what the first table sends, and what a dropped punch lets go. | Ten mutants of the new code, the three of the review among them: each fails a test. One passed at first, and got its test |
| 5, operators read nothing of the limit | `config.md` (`pg_count`) and `troubleshoot.md` (UNAVAILABLE) say it. | - |
| 2, `pool_room_test.go` | Formatted in the tree lint ran in, not committed. `cloud/sendbound` has that commit (d1b3a7e0). | - |

**What ends the stall (read, not run):** the PG's return, and nothing else is needed. The write that waits is answered then, and the rest goes on. A remount does not help: a table that names a split never drops it, so the new mount has the same limit from the start, and may lose the writes that wait. A node daemon's restart also makes a new client. The pages say so.

# The review's two tables

Same machine, idle, base-room13 beside this branch. Three runs each.

The client's own time for one punch, all PGs healthy:

| Chunks (hole) | PGs | Base | Now |
| --- | --- | --- | --- |
| 4,096 (16 GiB) | 128 | 0.065 s | 0.015 to 0.019 s |
| | 1,024 | 0.058 to 0.067 s | 0.021 to 0.024 s |
| | 4,096 | 0.064 to 0.081 s | 0.021 to 0.024 s |
| 8,192 (32 GiB) | 128 | 0.22 s | 0.05 s |
| | 1,024 | 0.20 to 0.21 s | 0.07 to 0.08 s |
| | 4,096 | 0.21 to 0.23 s | 0.07 to 0.08 s |
| 25,600 (100 GiB) | 128 | 2.2 to 2.3 s | 1.0 to 1.3 s |
| | 1,024 | 2.3 to 2.4 s | 1.0 to 1.3 s |
| | 4,096 | 2.2 to 2.5 s | 1.1 to 1.3 s |

One healthy 100-byte write and its answer:

| Writes that wait, each in its own stopped PG | Base | Now, none queued behind | Now, one more behind each |
| --- | --- | --- | --- |
| 0 | 1.7 to 4.2 µs | 1.9 to 3.5 µs | 2.1 to 2.3 µs |
| 64 | 1.9 to 2.1 µs | 2.0 to 2.8 µs | 2.2 to 4.2 µs |
| 1,000 | 5.5 to 7.2 µs | 5.5 to 7.6 µs | 6.4 to 7.2 µs |
| 4,000 | stalls | 20 to 28 µs | 14 to 21 µs |
| 10,000 | stalls | 62 to 85 µs | 52 to 74 µs |

- The rows of 0 to 1,000 are the base's within the noise of these runs. "Stalls": the base has no number, as it sends no write more once its one window is used up (#503).
- One stopped PG with 10,000 writes queued: 1.9 µs for each healthy write, as with none (the review had 230 µs).
- All waiting writes due in one call: 4,000 take 2.2 to 3.1 ms (base 3.0 to 3.2), 10,000 take 6.4 to 6.9 ms (the review had 45 to 58; the base sends only 4,097 of them).
- What is left is `pump`, which still walks every request in flight at each event: the 62 to 85 µs above, and most of the 1.0 to 1.3 s. A heap by due time would end it; not done.

# Item 6: seed 679545230

**Cause (run).** The primary's own disk lacked nothing in interval 2, so it only passed the recovery write on to disk 3, and its store logged nothing of it (`Relay`, `replica_recover.go:773`). Disk 3's answer never came. Interval 4 then listed the chunk on the old primary's disk, and only that decision ended the write. The trace records it as recovered, version 0, interval 2. The spec's step for a late own copy asks, rightly, that the disk listed the chunk when the copy was ordered. It had not, so no step fitted.

**Why the order is a right one.** The write logged nothing on that disk. Its end brings no version back and clears no list. The disk serves nothing of the chunk until its own refill.

**Fix.** In `trace_epoch.tla` alone, such a record changes nothing (`Relayed`). The plain `recovered` line had the same gap, where the primary leads again. `TestConformScriptedLateRelay` plays both orders and looks at the disk as the write ends. Both traces were refused before, both pass now.

**`cloud/laterefill-c` does not cover it** (run: refused at the same lines with its commit), and this commit does not need it, so I did not cherry-pick it.

**Where the two meet.** I merged them in a scratch tree, not pushed: the scripted traces of both pass. In `trace_epoch.tla` keep both definitions (`CopyRead`, `Relayed`). In the `recovered` line take theirs, with `~Relayed(l) /\` first. laterefill-c on `cloud/base-wait14` itself conflicts as its report says.

# Checks

| Check | Result | Time |
| --- | --- | --- |
| `scripts/lint.sh`, `MODEL_GATE_BASE` at base-room13, on 2244b7219 with finding 2's file formatted | pass, with the vulnerability check | 18 min |
| `scripts/pathcost.sh --check epoch recall` | pass | 13 s |
| Whole `internal/node`, `internal/fsclient`, `internal/chunkstore` | pass | 12, 25, 54 min |
| Whole importers: `tools`, `ops`, `frontend/fuse`, `driver`, `storetest`, `looptest`, `meta`, `cmd/rock-solid` | pass | 14 min |
| 100 fresh seeds from 346630494 of 18 seeded tests with resends or splits | 17 pass; the swarm run fails at one seed, below | 81 min |
| Conformance: resend, primaries and voters, 40 fresh from 294989472 | 200 pass | 31 min |
| The same, seeds 0 to 39 | 200 pass | 37 min |
| Seed 679545230 | both traces pass | 36 s |
| `scripts/conform.sh plants slow` | pass: the planted traces are still refused | 29 min |
| `BenchmarkClientWrite`, `BenchmarkClientRead` | 0 allocations | - |

- The whole packages and the conformance runs used the state of `cloud/waitfix14`. It differs from the final one by one test in `client_made_test.go` and by commit messages; that test passes on the final tip.
- **The swarm run fails at seed 346630554, and the same way on base-room13:** the calls on name "s1" fit no order. The review found the same kind at 328842101. Not looked into. The 39 seeds after it, which the failure had cut off, pass.
  Replay: `go test ./internal/node -run '^TestTheSwarmRunKeepsItsInvariants$' -seed 346630554 -seeds.first=346630494`
- No epoch configuration can reach the change: only the trace spec changed, so none was run.

# Also

- `cloud/sendbound` changes the same loops of `client.go` (`SetTable`, lost peers, `recv`, `pump`). Whichever lands second meets conflicts: the loops now go over slots (`op := &c.ops[s]`), and `number` is no longer called from `pump`. Not merged here.
- `scripts/lint.sh` with `KEEP_GOING=1` fails in `workflow-scripts-test.sh`, whose own test inherits the variable. Without it that test passes. Not fixed.

# Left

- An old release beside this one, and finding 1 through a mounted file system: not run.
- `scripts/fault-cost.sh`: not run, as no step after a fault changed.
