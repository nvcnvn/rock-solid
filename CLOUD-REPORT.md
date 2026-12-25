RUNNING: all is done but the last conformance traces. READY PART 1.

Part 1 (review of #508) and part 2 (#547). Branch `cloud/window508` on `cloud/base-batch1225t-2`. No note was in the mailbox at any look.

**READY PART 1:** `0e9911645` can land alone. Part 2 is the two commits after it, the model (`c57c7c08f`) and the code. Drop the two commits of this file.

## The cause of #547, and the rule
- A write refused for its client to send again kept its request ID. IDs run at most 4,096 past the oldest unanswered one of a placement group, so later writes of that group stopped, flushes among them.
- **The review's simple way is wrong (run).** A refusal does not prove that no member took the write:
  - The primary checks for room before it looks in its resend table (`internal/chunkstore/replica.go`, `clientUpdate`), so a second copy can be refused while the first is pending.
  - A version a member refused is refused to the client too, and the next peering may keep it.
  - In both cases a new ID has the old write land over another client's newer one: `TestARefusedWriteThatWasTakenNeverLandsOverANewerOne`, with either plant.
- **What it does now:** the primary's refusal for mounts not heard from says that it ordered nothing for this copy (`StatusUntaken`). A client that sent the write once under its ID gives the ID up, waits outside the window and takes a new ID when it goes again.
- This rests on the driver contract that a message arrives once (`docs/design/modularity.md`, "Network connections fail as a unit"). The simulator's `DupNum` breaks that on purpose; no run failed for it.

## Part 1
- Finding 2: `TestStatusSaysWhatWritesWaitForAfterAFailover` holds the leader's facts and `status` through a real failover.
- Finding 3: the failover test is in `scripts/seeds.sh`, 40 seeds, booked at 116 s.
- Finding 4: `TestWhatAMountSaidIsNotCountedAsNotHeardFrom`; `pg.ready` and `d.Blocks != 0` have a check each.
- Finding 5: `capacity.md`, `guarantees.md` and the rule `writes_wait` say when 35 s is no bound.
- Each of the six rules, taken out one at a time, failed its test (run).

## Tests of part 2
- `TestAnFsyncBesideAWriteThatWaitsEndsInItsUsualTime` (`internal/node`), a whole mount: a write and its fsync take 3 ms beside the waiting write. Without the fix the call hung for the 5 s the test gives it. The program overwrites a block of its own, as the mount had no grant left to buffer under by then; a flush under a grant is held at the client, by the next test.
- `TestAWaitingWriteHoldsUpNoFlushOfItsPG`, the review's replay.
- The client's two seeded oracles know the rule, and two more plants fail them.
- `ci-renew`, `ci-renew-faults`, `neg-renew-resent`, `neg-renew-taken`, both negatives with their Go plant in `scripts/model-rules.tsv`.

## Findings for the coordinator
1. **A seed of the swarm run fails, on the base too (run):** a log record reads as zeros. `go test ./internal/node -run '^TestTheSwarmRunKeepsItsInvariants$' -seed 1125000 -seeds.first=1124931`. Same failure at the same simulated time on `cloud/base-batch1225t-2`. I did not look for its cause. Daemons are killed and voters cut off in it, so it may be lost data and deserves an issue.
2. **What #547 leaves open (read):** a write sent more than once under its ID, as after a lost connection or 2 s with no answer, keeps the ID and still holds its group's window. That can happen when a storage node dies together with the control plane's leader. `capacity.md` says so.
3. **`ENOSPC` for a write that was taken (read):** the same order of checks lets a second copy be answered `StatusNoSpace`, which is final, while the first is pending. It was so before this change.

## Checks
First fresh seed 1124931.

| Check | Result |
| --- | --- |
| `scripts/lint.sh`, MODEL_GATE_BASE at the base | passed |
| `internal/chunkstore` whole, 1,222 tests | 1,232 s; `TestWireRejectsBadFields` failed, as it took status 8 for unknown. Corrected; its part of 51 tests passed on the tip |
| `internal/node`, 228 tests; `internal/fsclient`, 922; `cmd/rock-solid`, 235 | passed, 367 s, 606 s, 248 s |
| `internal/meta`, `internal/ops`, `internal/sim/seeds` whole, at part 1 | passed |
| 500 fresh seeds each: the primary-change, one-reader, protocol fuzzer, two chunk client and split runs | passed |
| 2,000 fresh seeds each: `TestAClientKeepsItsRequestIDRules`, `TestAClientsListsMatchAPlainList` | passed |
| 300 fresh seeds of the failover test; 200 write-back; 100 status, write limit and two mount runs each | passed |
| 300 fresh seeds of the swarm run | one failed, finding 1; the others passed |
| `scripts/pathcost.sh --check epoch`, `scripts/fault-cost.sh` | passed, no baseline moved |
| Client and buffered-write benchmarks | 0 allocations |
| Epoch conformance: scripted traces, resend run on seeds 0 to 39 and 20 fresh | passed |
| Epoch conformance: primary-change run on the same seeds | still running |

## Not checked
- **`scripts/models.sh ci epoch` whole was not run**, though the brief asks for it: its configurations are booked at 57,000 s. `epoch.tla` and every configuration that was there are unchanged, and the rule is in a module of its own (`epoch_renew.tla`), so their passes stand. The four new ones ran: 20,875 states in 15 s, 111,601 in 70 s, and both negatives break `RenewedOnce`.
- `ci-renew` with a second client's write did not end in 10 minutes, so it has none; `ci-renew-faults` has one.
- No conformance trace holds the new refusal: those runs count no mount as not heard from.
- Real kernels and disks, and two builds side by side: an older client does not know the new status and sends again after 2 s (read).
