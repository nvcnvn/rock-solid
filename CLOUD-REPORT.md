# Second review of the share of a storage loop's buffers (#362)

Reviewed: `46e3d73c4` on `7d0285cb1`. Nothing was changed but tests under `internal/`, named `*_review_test.go`; those of the findings fail, by design.

## Verdict: FIX

The two corrections of the first review hold. Five new blocking findings. B1 and B2 leave writes with no answer for as long as a
disk is busy, each fixed by a line or a few. B3 and B4 come from how members' copies are counted, on a disk much slower than its peers;
in the simulator B3 is also what makes one client's slowest write take longer, which is not needed. B5 is a seed of the per-commit
seeds that fails every time, for the test's time limit and not for lost data.

All blocking findings were run, in the simulator only. "Before" is this code with the share and its bounds off, not `7d0285cb1` itself.
The fixes named were tried on a copy and are not pushed.

## Blocking

**B1. A write to a chunk that waits for recovery is refused for ever beside a busy PG.** `internal/chunkstore/replica.go:1062`
- `roomToKeep` counts every ordered write that waits for a member. A busy disk is past half the share all the time, so the write is refused
  each time, and the refusal comes before `l.urge(u.Chunk, true)` (line 1066). Only an urged chunk is copied past the grants' room, so
  where recovery waits for room nothing copies it. Where it has room, the write waits for the chunk's turn.
- Repro: `TestReviewAWriteToAListedChunkIsAnsweredBesideABusyPG`. No answer in 30 s, 287 refusals; without the bound 15 answers, the slowest 2.0 s.
- Fix: urge before the refusal. Then 7,118 answers, the slowest 106 ms.

**B2. A new mount's writes are refused and nobody fetches the table that knows it.** `internal/chunkstore/replica_park.go:146`
- `parkSessions` returns before it sets `FetchSessions` when there is no room to keep the write. A storage node learns of a new session by
  that fetch; the control plane pushes a table only when a session is fenced. A smaller write that finds room, or a read with a newer
  floor, would end it.
- Repro: `TestReviewAWriteRefusedForRoomStillHasItsTableFetched/session_table,_24_writers_wait_for_disk_4`: no ask in 10 s, 189 refusals.
- Fix: ask for the table on that refusal too. Then the test passes. `park` (line 43) also returns before its `fetch`; there another path
  fetched the placement table in the test, so this is minor.

**B3. Members' copies use up the clients' part.** `internal/core/pool.go:83`, `internal/chunkstore/admission.go`
- One counter serves both limits. Copies may hold a quarter, so while they hold an eighth no client's write is read at that disk.
- A slow disk's own client: disk 1 is 20 times slower and a member of PGs three others lead. Four writers of 4 KiB to a PG it leads,
  60 s: `TestReviewASlowDisksOwnWritesGoOnBesideItsPeersCopies`.

  |  | writes | slowest | links lost |
  | --- | --- | --- | --- |
  | before | 52 | 5.8 s | 0 |
  | now | 10 | 59.6 s, the whole run | 6 |
  | a counter for each | 100 | 2.9 s | 0 |

- One client with 32 MiB in flight, its slowest write: `TestReviewOneClientsSlowestWrite`. Throughput is the same in all three.

  |  | before | now | a counter for each |
  | --- | --- | --- | --- |
  | 1 MiB writes | 219 ms | 930 ms | 219 ms |
  | 4 MiB writes | 184 ms | 420 ms | 184 ms |
  | 1 MiB, disks 10 times slower | 1.9 s | 3.0 s | 1.9 s |

- Fix: count clients' writes and members' copies apart, the copies of a long write with the write. The line, crowd and read tests picked
  for it pass so; the whole package and the seeds were not run on it. The bound on what writes hold rises from about 44 MiB to about 56 of 64 by the design's own sum: to be decided.

**B4. A slow member's full share stops reads at the other disks.** `internal/chunkstore/admission.go`, `WriteShare`
- A held link is not read at all. The read leases between primaries and members travel behind the copies on it, and lapse after 4 s.
- Repro: `TestReviewReadsAtTheOtherPrimariesBesideASlowDisk`. With disk 1 20 times slower, 79 of 200 reads at disks 2 to 4 are refused, 27 at
  30 times, none at 5 and 10 times. Before: none at any.
- B3's fix does not help (102 of 200). With it and copies at half the pool none is refused, which shows the cause but may not fit the
  pool. Other ways: a link of their own for leases, or primaries that keep less waiting for one member.
- Raft messages to a MetaStore replica on the same loop share those links too (read, not run).

**B5. `scripts/seeds.sh` fails on this branch.** `internal/chunkstore/chunkhist_test.go:21`, `checkTimeout`
- `TestChunkClientsWriteAcrossPrimaryChangesAndAFence`, seed 207 of its 500, one that forms the line: "the check of 1844 operations ran past 30s".
  It fails each time here, also alone on the idle machine, and passes on `7d0285cb1`.
- With the limit raised the same history is found linearizable, the test taking 62 s. So no write is lost; the line makes histories
  that take longer to check.
- Repro: `go test ./internal/chunkstore -run '^TestChunkClientsWriteAcrossPrimaryChangesAndAFence$' -seed 207`.
- Fix: a longer `checkTimeout`, or shorter histories in the runs with the line. Wider sweeps may find more such seeds.

## Minor

- **The commit message's cause for the 1.2 to 1.3 s** ("they wait unread behind the others on its link") does not hold in the simulator: see B3. (run)
- **Loops full of each other's work stop for good on a pool under 32 MiB.** One 4 MiB frame past the clients' eighth then fills the copies' quarter
  on every loop, and no copy gets in. `TestReviewLoopsFullOfWholeChunkWritesGoOn`: 64 and 32 MiB go on, 24 and 16 MiB answer nothing more.
  Production's pool is fixed at 64 MiB (`cmd/rock-solid/loops_linux.go:17`), so this cannot happen today, but nothing states or checks it. With
  a counter for each share (B3) all four sizes go on. (run)
- **`docs/operator/concepts/performance.md:33`** says "up to about 1.6 s", the message 1.2 to 1.3 s. "Reads always find memory" is true of memory
  only: a mount's reads wait behind its own writes on the same link. (read; the wait was seen in an earlier form of B4's test)
- **`turnFor`, `replica_turns.go:28`**: 13.2 s is `PeerTimeout` (10 s) + `ClientRetryMax` (3.2 s), so it follows a change of those two but not of
  `ClientResendAfter`. With an 8 s hold, raising that past 5.2 s would lose places again, and nothing says so. (read)
- **Three rules no test notices when removed**: `behind(..., false)` at `replica_turns.go:149`, which looks redundant as `stuckOn` already counts
  the writes ahead; the timer set again at line 189; `still == 0` at line 207, which on a 64 MiB pool never decides, as the longest write
  is exactly half the share. (run)

## What holds

- **Can it stop for good?** Beyond B1 and B2, not with a pool of 64 MiB. 300 seeds of each of 6 fault and read runs, each with the line's small
  share, all ended. The primary-change runs never draw the share, so they were given it here: 300 seeds
  of each of 6, all passed. A first try with shares smaller than those runs' writes stopped for good, which is the minor finding about pools under 32 MiB.
- **Safe writes:** the same runs lost no acknowledged write and applied none twice.
- **13.2 s:** a client that sends again every 2 s, as the real one does, keeps its place though each send is read 25 s late: 16 answers in two
  minutes. One whose next send waits for the one before gets none from 15 s on; at 12 s it is served.
- **Accounting:** the share was empty at the end of the three `TestReplicatedWritesSurviveFaults*` runs above, and after 24,000 rounds of mixed failures at the
  driver (`TestReviewTheShareComesBackAfterMixedFailures`): cut and corrupt frames, stopped peers, closed links, buffers shrunk or kept.
- **Small writers beside large ones** (`TestReviewSmallWritersBesideLargeOnes`): slowest 0.6 s, before 3.1 s; with a slow member 2.0 s both ways,
  and 1.0 to 1.2 s for the PG without it, before 1.9 to 2.0 s.
- **A stopped mount:** another's first writes take 13.0 s with 32 or with 64 places.
- **The merge with `7d0285cb1`:** unfound is answered before room is asked for, and a give-up ends the interval and so its places. (read)
- **Each new rule changed, 34 changes:** 30 made a test fail, one made the tests run out of memory, three are listed under Minor.

## Checks

| Check | Result | Time |
| --- | --- | --- |
| 1. `scripts/lint.sh`, `MODEL_GATE_BASE=7d0285cb1` | PASSED, govulncheck could not reach its database | 189 s |
| 2. `internal/chunkstore` | PASSED, alone | 1,109 s |
| 2. `internal/driver/tcp` | PASSED | 4 s |
| 2. `internal/node` | PASSED | 498 s |
| 2. The other importers | PASSED | 1,443 s, and part of a first run cut at 30 min |
| 3. Seeded tests of chunkstore, own counts | FAILED: 1 of 52, seed 207 (B5); the other 51 PASSED | 5,114 s, and 231 s for the first three |
| 3. 300 seeds of each of 6 fault and read runs, every seed with the line's share; of 2 more that have no such setting | PASSED | 1,590 s |
| Added: 300 seeds of each of 6 primary-change runs, with the share and the line | PASSED | 1,240 s |
| 4. `scripts/fault-cost.sh` | PASSED, `node-reboot` on its second measure over 72 seeds | 107 s |
| 4. `scripts/pathcost.sh --check epoch` | PASSED | 6 s |
| 4. Benchmarks | PASSED: 36 of 37 at 0 allocations; `BenchmarkSettleHeld` has 16, as on `7d0285cb1` | 294 s |
| 5. `scripts/conform.sh`, every trace, so epoch's scripted ones too | PASSED | 1,456 s |

- The first run of `internal/chunkstore` was killed for memory after 346 s: a test of this review ran beside it. It was run again.
- The first run of the other importers was cut off at a time limit of this machine; the packages it had not finished were run again.

## Not checked

- Anything on real disks and a real network: the message's Linux table, and how B3 and B4 look there.
- `7d0285cb1` itself as "before".
- Raft elections behind held links, and more than four disks.
- A loop that restarts in the middle of a frame.
