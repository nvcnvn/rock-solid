LAND part 1 (`0e9911645`). LAND part 2 (`c57c7c08f`, `08a3bda39`).

Review of `cloud/window508`. No finding is blocking. Drop the commits that hold only this file. My tests are two commits on top: two of
them fail on purpose, for findings 1 and 2, so do not land those two with the change. No note was in the mailbox at any look.

**The worst outcome was not found.** For a write to land twice, a primary must order it under a request ID its client gave up. A new seeded run
(`TestAGivenUpIDIsNeverTakenAcrossFaults`) has every primary switch at random between "full but for mounts not heard from" and "room", beside
crashes, cuts, lost connections, moved primaries and a fence. Until now no such run gave that refusal. Over 1,000 fresh seeds, the 642 where a message arrives once
gave up 89,760 IDs, and none was ever ordered. The run can fail: with either half of the rule planted away, some of its first 12 seeds break it.

## Findings

| # | Class | Worse than main? |
| --- | --- | --- |
| 1 | FOLLOW-UP | yes, in a narrow case |
| 2 | FOLLOW-UP | no, the same |
| 3 | FOLLOW-UP, a missing test | new code; the code is right |
| 4 | FOLLOW-UP, to write down | yes, a new reliance; no fault in production found |
| 5 | NIT | - |

1. **Retries of waiting writes use up the window that another write holds** (`internal/chunkstore/client.go:636`, `renew`; run). Each try takes a new
   ID, and IDs are counted over the whole mount. A write sent twice still holds its group's window. Beside it, 200 waiting writes stop every new
   write of that group, flushes too, after 20 tries each (about 60 s at the longest pause), with 20 other writes made. On main the retries take no ID, and the same
   test ran its 200 rounds without a stop. By the pauses, about 270 writes waiting at once would do it within the 35 s of a failover (computed, not run).
   So `docs/design/capacity.md` ("once the mount has sent 4,096 more") is wrong there. A possible fix, not tried: give the ID up only when
   another write of the group waits for the window.
   Replay: `go test ./internal/chunkstore -run TestRetriesOfWaitingWritesLeaveTheWindowToOthers`
2. **A program is told `ENOSPC` for a write that then lands** (`internal/chunkstore/replica.go`, `clientUpdate`: the check for room comes before
   `resent`; run, and it fails on the base too). The first copy waits for a member, the second is sent after 2 s and finds the pool full, and
   `StatusNoSpace` is final. The block then reads the refused data. By reading, it does not land over a later write, as it was ordered first and is not sent again. The cost is changed bytes
   and used space after an error. The author's finding 3 is right.
   Replay: `go test ./internal/chunkstore -run TestNoENOSPCForAWriteThatLands`
3. **No test holds the timer of waiting writes** (`internal/chunkstore/client.go:693`, the loop over `c.untaken` in `pump`; run). With it taken out, the
   author's client tests pass, and an idle mount's write never goes again once its pause passes 2 s: the program hangs with the pool long
   free. `TestAWaitingWriteOfAnIdleMountGoesAgain` (`unheard_idle_test.go`, on this branch) passes on the change and fails on that mutation. Please take it.
4. **The rule needs the network to deliver a message once** (run). Where the simulator delivers one message in 50 twice, 10 of 358 seeds ordered an ID
   that was given up. The driver contract (`docs/design/modularity.md`, "fail as a unit") rules this out, and TCP keeps it (read). But the
   older rules hold under duplicates, and the epoch model takes one as a second send, which the client cannot know of. `chunkstore.md` should say that this rule rests on the
   contract, for whoever writes the next driver.
   Replay: `go test ./internal/chunkstore -run TestAGivenUpIDIsNeverTakenAcrossFaults -v -seeds.first=51881900 -seeds=1` logs it; the test only counts such seeds.
5. **`EvPeerLost` over `c.untaken`** (`client.go:539`): taken out, no test fails. It only shortens a pause (read).

## The brief's questions
1. **`StatusUntaken` has one source**, `refuseFull` (`fill_view.go:145`), called from one place, which drops the copy (read). It does not look for an earlier copy of the
   same ID: one may be pending or logged. The client's "sent once" covers that. Held, parked and out-of-counter copies are the same single copy taken up again. The run above covers moved primaries, restarts
   and the fence; splits only by reading and by the split runs, which do not give this refusal.
2. **Every second send sets `again`** (`send`, `client.go`): no answer in 2 s, a new connection, a new table, a moved primary (read). A late answer finds no
   ID, or a write sent twice, and changes nothing. A daemon's successor has its own incarnation, whose fence covers an old copy, as on main (read).
3. **A waiting write is found** by `Pending`, `Abandon`, a new table and a lost connection (mutations). Flush, fsync, close and drain wait on the
   request, not the ID (read). 6,000 waiting writes each completed once (run). A write cannot be interrupted, as on main (read). Two writes to the same bytes,
   the first waiting: the second lands first and the first over it, with or without the change (run). Neither had returned before the other began, so either order is allowed.
4. **Bounds:** the buffers of waiting writes come from the mount's pool, as before. All 6,000 ended within 100 ms of the first try once there was room, in the order they fell due. 3,000
   waiting writes make another write's client work 27 us, against 19 us with IDs kept and 3 us with none waiting (run, on a busy machine).
5. **Mixed builds** (run at the client): one from before the change cannot read the status, sends every 2 s under its ID and completes once there is room. A new client with an old
   primary gets `StatusRefused` and keeps its ID, as main does. After the first release a new status would need the format level (`wire-messages.md`, Across releases).
6. **`ENOSPC`:** finding 2.
7. **The model** says what the code promises, for one renewal. It leaves out: delivery once (finding 4); a second and later renewal, where the same
   argument holds again; the trim's watermark and the window (so not finding 1); a fence or split beside a renewal. No conformance trace holds the refusal.

**Mutations:** 18 rules of the code changed one at a time against the author's tests: 16 caught, 2 survived (findings 3 and 5).

## Checks
On `cloud/window508` as pushed, 4 CPUs, several at once. First fresh seeds: 52049435, conformance 52261835, my run 51881547.

| Check | Result |
| --- | --- |
| `scripts/models.sh ci`, the four renew configurations | passed: 20,875 and 111,601 states; both negatives break `RenewedOnce` |
| `internal/chunkstore`, `node`, `fsclient`, `meta`, `cmd/rock-solid` whole | passed: 2,512, 671, 1,325, 171, 392 s |
| 1,000 fresh seeds each: `TestAClientKeepsItsRequestIDRules`, `TestAClientsListsMatchAPlainList`, `TestAMountsWritesLandOnceAcrossSplits`, `TestPeeringKeepsAcknowledgedWritesAcrossPrimaries`, `TestChunkClientsWriteAcrossPrimaryChangesAndAFence`, `TestChunkClientsNextHolderOnAnOldTable`, `TestP7SplitsAPoolWithWritesInFlight` | passed |
| Epoch conformance: scripted, resend runs on seeds 0 to 39 and 20 fresh | passed, every trace with a verdict |
| `scripts/pathcost.sh --check epoch`, `scripts/fault-cost.sh` | passed |
| Client and buffered-write benchmarks | 0 allocations |
| `scripts/lint.sh` on this branch, before this report | passed |

## Not checked
- The six rules of part 1 were not mutated again; its tests ran and its diff was read.
- The author's failing swarm seed (1125000, on the base too) was not looked at. It may be lost data and still needs an issue.
- Real kernels, disks and networks, and two builds side by side in one cluster.
