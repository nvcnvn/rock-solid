READY: the smaller rule cures #362 and passes every measure of the brief; every check passed, two seeded tests on fewer than 300 seeds for want of time.

# A simpler rule so reads always find memory (#362)

Branch `cloud/roomlean` on `cloud/base-stack-c` (`b312bf582`). Mailbox: none until about 04:00 UTC; then one note, no push notifications, which was followed.

**It is six commits, not one.** The first was pushed early, and later corrections could not be forced over it. To land: squash the first five
(`85e942757` to `9171a5ac6`; the first holds `Fixes #362`, but its message is short: this report has the reasons), keep `e5bcc3276` as a
commit of its own, since it fixes a fault main has too, and drop this report.

## What was chosen, and why

Candidate A, with one change. A buffer taken for a write says so. It is refused while the buffers writes hold leave less than a
quarter of the pool (clients' writes and what the primary makes of them) or an eighth (members' copies). A connection that finds no
buffer waits as today. There is no line of places, no share per kind and no new refusal in the replica.

- **The change:** the brief's rule looks at what is free. With it, 52 MiB of reads in flight stopped every write at that disk (0 answers in
  3 s; main goes on). So the pool counts what writes hold, one number for all kinds.
- **A passes each measure of the brief.** B, with a counter for each kind and B1, B2 fixed, still fails B4.
- **The line of places is not needed for #362.** It does buy something: see the slow member in the table, and "What is left".

## A fault of main's, found by the seeds and fixed

**A PG can stop taking writes for as long as its primary runs.** A write that finds no buffer for its members is refused, but its client heard so
only once every earlier write of the chunk had ended. If a member then failed one of those, the primary waited for the refused write before it asked
for the next interval, and the earlier writes waited for that interval.

- Main reaches it when the pool is empty at that moment. The room kept from writes makes it likelier: a write that waited in the store may find that room used up.
- Fix: the refused write is answered at once (2 lines in `store.go`). Nothing of it was logged or sent.
- `TestAWriteWithNoBufferForItsMembersDoesNotHoldUpTheNextInterval` fails on `origin/main` (`faf6c4bcf`) and on the base, and passes here.

## Main, A and B

All in the simulator, 64 MiB pools, unless it says otherwise. B is `46e3d73c4` on the same base with B1, B2 and B3 fixed; B5, a test's time limit, was left.

| Measure | main | A | B |
| --- | --- | --- | --- |
| Size: code / tests, lines added | | 185 / 724 | 490 / 1,518 before the fixes |
| Writes of 1 MiB fill every pool: writers with no answer after 5.5 s | 192 of 240 | 0 | 0 |
| The same, 4 MiB writes | 51 of 60 | 0 | 0 |
| The same, 128 KiB writes | 960 of 1,920 | 0 | 0 |
| Reads refused beside them, of 60 (1) | 0 | 0 | 0 |
| Loops full of 2 and 4 MiB writes that owe each other copies, writes in 3 s | 0 | 174 | 169 |
| B1, write to a chunk that waits for recovery, slowest | 9 ms | 9 ms | 106 ms |
| B2, a new mount's table is fetched | yes | yes | yes |
| B3, disk 20 times slower, its own clients in 60 s: writes, slowest | 52, 5.8 s | 52, 5.8 s | 100, 2.9 s |
| B4, reads refused at the other disks of 200, disk 10 / 20 / 30 times slower | 0 / 0 / 0 | 0 / 0 / 0 | 20 / 102 / 100 |
| One client's slowest write, 1 MiB / 4 MiB | 219 / 184 ms | 219 / 184 ms | 219 / 184 ms |
| The same, disks 10 times slower | 1.9 / 1.8 s | 1.9 / 1.8 s | 1.9 / 1.8 s |
| Writes waiting for a slow member that stop the disk's other PGs | past 32 MiB | past 24 MiB | none seen at 40 MiB |
| #474, TCP driver test: links of 32 / 48 / 80 with nothing in a minute | 1 / 16 / 30 | 6 / 22 / 46 | 11 / 27 / 59 |

(1) The simulator breaks a link when a pool runs dry, which frees its buffers, so main refuses no read here. The issue's own measure, at the
store, does show it: `TestReadsFindBuffersBesideMoreWritesThanThePoolHolds` fails with the limits off and passes with them.

A's numbers are of the final code but the slow member's at 40 MiB, B1's and B2's, which were taken with the limit on free bytes; the branch's tests cover those cases on the final code.

## What each part is for

Each was taken out alone, on the first commits, and at least one test failed: the limits; a client's write asking for twice its length; copies having more room
than clients' writes; the second buffer and the cut-up buffers counting as writes'; frames to a member counting; their data sent in
place once room is short.
Left out of B as nothing needed it here: the line, the bound on writes kept for a table, the end of stalled frames, the smaller read-ahead.

## Checks

On `e5bcc3276`, the last commit with code, unless it says otherwise. The seeds shared the machine with the package runs.

| Check | Result | Time |
| --- | --- | --- |
| `internal/chunkstore`, whole | PASSED | 1,964 s |
| `internal/node`, `cmd/rock-solid`, whole | PASSED | 569 s, 305 s |
| `internal/core/...`, `internal/sim`, `internal/loop`, `internal/driver/tcp` | PASSED | under 60 s |
| The other packages of `internal/driver` and `internal/loop` | PASSED on `81171c2a6` and on `85e942757`; nothing they use changed since | 4 s, 59 s |
| `scripts/lint.sh`, `MODEL_GATE_BASE` at the base | PASSED | 147 s |
| `scripts/fault-cost.sh` | PASSED | 149 s |
| `scripts/pathcost.sh --check epoch` | PASSED | 8 s |
| Benchmarks of `core`, `driver/tcp`, `chunkstore`, `loop`, `node`, before the last fix | 0 allocations but `BenchmarkSettleHeld`, 16 as on the base | 321 s |
| 300 fresh seeds of each seeded test of `internal/chunkstore`, first seed 22888291 | PASSED: 50 of 52 at 300 seeds | about 9,000 s |
| `TestRotAmongFaultsOnSlotDisksIsRepairedOrTrulyLost`, same first seed | PASSED with 40, its own count; with 300 it met the script's 30 minutes, no seed having failed | 218 s |
| `TestWriteAdmissionHoldsAt90And95PercentFull`, same first seed | PASSED with 12, three times its count; 300 would take 14 hours of cpu | 374 s |
| 100 fresh seeds of each of the 19 of `internal/node`, first seed 85047350 | PASSED | 4,373 s |
| `scripts/conform.sh`, the 20 epoch trace tests, `FIRST=62028684 COUNT=30` | PASSED | 1,909 s |
| Seed 207 of `TestChunkClientsWriteAcrossPrimaryChangesAndAFence` (B5), before the last fix | PASSED | 1 s |

- An earlier round, first seed 36333730, failed at 36333915 and 36334003 of `TestReplicatedWritesSurviveFaults`; both pass on the base and on main, whose pools never run dry there. That is the
  fault above; both pass now. The round was stopped and drawn anew.
- `TestTheProtocolFuzzerKeepsTheChunkServersInvariants`, seed 3, failed once: the test's own doing, as this branch had given fuzzed runs too small a room. They keep the whole pool now.
- `BenchmarkWriteWhileFactsRequested` failed once (61 allocations for 60 over 300 writes) beside other runs. Alone it passes here and on the base.
- One fault or read run in four now has room for only one or two of its longest writes.

## What is left

- **#474 stays open and begins sooner**, see the table.
- **A slow member** stops writes to the disk's other PGs past 24 MiB waiting, for 32 MiB on main. One mount with 32 MiB in flight to such PGs can reach it.
- **Peers stopped inside a frame** (SIGSTOP) keep that frame's buffer, as on main. By the sum, 11 of them inside 4 MiB writes shut out other 4 MiB writes; on main 16. Not run.
- **Writes from mounts the store does not know** wait for the session table, up to 64 of them and, as on main, with no limit in bytes. While the
  control plane does not answer, whole-chunk writes of new mounts can so keep out other mounts' writes at that disk; reads go on, which on main they do not. By reading, and seen in a fuzzed run that never hands the table over.
- **Many links waiting:** past 4 MiB of read-ahead on the heap some close, as on main (24 of 90 links in half a second, main 26).
- **Nothing was run on real disks or a real network.** The operator page's numbers are the simulator's and say so.
