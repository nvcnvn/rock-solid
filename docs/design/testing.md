# Testing strategy

Most bugs live in interleavings that a real cluster hits rarely and can't reproduce. So most testing happens in deterministic simulation, and real hardware confirms what simulation can't model.

| Layer | What it catches | Tools |
| --- | --- | --- |
| 1. Deterministic simulation testing (DST) | Interleaving bugs across crashes, partitions, disk faults and lost recalls; reproducible from a seed | Own simulator over the sans-IO core; event loops and drivers stepped on scripted clocks by the same scheduler |
| 2. Protocol model checking | Design bugs in epoch changes (per-PG intervals, peering, read leases, Raft fortification), sessions and fencing, cache-mode recalls and purges (phase 2); snapshot cuts and pool moves (phase 11); cross-shard commit (phase 13) | TLA+ specifications checked with TLC in CI, in the style of etcd-raft's |
| 3. Consistency checking | Reads that no valid ordering could produce; close-to-open violations | Porcupine (Go), Jepsen Elle |
| 4. Real-cluster fault injection | Kernel, FUSE, firmware, fsync and RDMA behavior | device-mapper, SPDK error/delay bdevs, eBPF error injection (`bpf_override_return`), `tc netem`, `nftables`, `kill -9`, power cuts |
| 5. Heterogeneous matrix and property tests | Placement and rebalance bugs on mixed hardware | Generated matrix, seeded property tests, native Go fuzzing of every decoder |
| 6. Conformance suites | POSIX and protocol compatibility gaps | `pjdfstest`, `fsx` (single and multi-client, with end-of-file pollution `-e` and mapped operations), xfstests `generic/029` and `generic/030`, SQLite's own Tcl suite (its locking tests with the second process on another node's mount), `csi-sanity`, Kubernetes storage end-to-end tests, Ceph `s3-tests` |
| 7. Performance regression | Latency, CPU and recovery regressions | `fio` and metadata benchmarks nightly → VictoriaMetrics → Grafana; eBPF off-CPU and latency profiles to explain regressions |

## A bug, from seed to fix

```mermaid
sequenceDiagram
    participant G as Gate and sweep
    participant T as Seeded test
    participant I as GitHub issue
    participant F as Fleet triage
    participant D as Developer
    G->>T: scripts/seeds.sh over a range of seeds
    T-->>G: seed fails: replay command, state dump, facts directory
    G->>G: replay twice (non-determinism?), write the ledger line
    G->>I: open or comment, needs-triage, replay and status --from output
    F->>I: class the seed by the model's rules
    D->>T: the seed's case as a regression test, failing without the fix
    D->>G: test and fix land; the fix closes the issue
```

1. Every seeded test runs the gate's seeds on every push, and the [seed sweep](#the-seed-sweep) runs further ranges of it at the head of main.
2. A failing seed prints the `go test` command that replays it, and its run's state dump or facts directory ([Debugging a failing seed](#debugging-a-failing-seed)).
3. The sweep replays it twice on its runner, writes the range's ledger line, and opens a GitHub issue labelled `needs-triage`, or comments on the open one for that test.
4. The fleet's triage classes the seed by the model ([Triage of a failing seed](protocol-models.md#protocol-models)); a daily retriage says whether it still fails.
5. The case, or a test of the failing seed, lands before the fix, failing without it. Nothing closes the issue but its fix.

## Promises

- **A seed replays exactly.** Two runs of a seed give byte-identical traces, across processes, `GOMAXPROCS` and `-race`, and a failing seed prints the one command that replays it.
- **A bug found is a test first.** The seed's case lands before its fix, failing without it, as a seeded test in the lowest layer it reaches.
- **Every seeded test runs on every push**, over the gate's seeds, and a change that adds one runs it over 10,000 seeds once, as Pebble stresses every test a pull request adds.
- **A check never shares the code's bookkeeping**, so a bug cannot hide in both ([Invariants](#invariants)).
- **Under CI a test missing what its job provides fails rather than skips** (io_uring, java and the TLC jar, root for a mount test given `RS_FUSE_DIR`), so a green job did not skip them ([Driver tests](#driver-tests)).
- **Real-kernel tests assert counts, orderings and lower bounds**, never exact timings, as TigerBeetle's IO tests do.

## When the tests themselves are wrong

| Case | What catches it | Where |
| --- | --- | --- |
| The simulator cannot find a bug class it should | Planted bugs it must find within the per-commit seeds | `internal/sim/toy` `TestEachPlantedBugIsFoundAndItsSeedReplays`; each model's plants in `scripts/model-rules.tsv` |
| A seed does not replay | Replayed twice on its runner; one that does not fail both times is marked as pointing at non-determinism | `internal/sim` `TestTwoRunsOfASeedGiveByteIdenticalTraces`; the double replay in `tools/sweep` |
| A check shares a bug with the code | Independent oracles: a plain byte-range model, a manifest decoded from the records written, a cleaner cost from the blocks written | [Invariants](#invariants), [Crash oracle](#crash-oracle) |
| `sim.Mount` misreads the kernel | (not built) Committed transcripts of real kernels replayed through it on every commit; today only the posix workflow's real-kernel runs | [Kernel transcripts](#kernel-transcripts), [Phase 6: testing](../checklist/phase-6-testing.md) |
| An encoder writes what the decoder misreads | Group commit and the LSM tree decode what they write, under `Check` | [The simulated disk](#the-simulated-disk) |
| A bug lies between components, or in a configuration no run draws | (not built) One whole-cluster run that draws its faults and configuration per seed | [Where the layers are thin](#where-the-layers-are-thin), [Phase 6: testing](../checklist/phase-6-testing.md) |
| The runs stop reaching a class of bug | New failing tests per thousand seed-hours stays level instead of falling | `scripts/sweep-rate.sh` |
| A CI job lacks what a test needs (io_uring, java and TLC, root) | The test fails under `CI=true` | `internal/testenv` `TestAMissingEnvironmentSkipsButFailsUnderCI` |
| A stepped loop blocks while it has work | The test fails at once | `internal/loop/looptest` `TestSteppedRunFailsALoopThatBlocksWithWorkPending` |

## Where the layers are thin

Seeds reach only what runs as a sans-IO machine, and two layers do not. A process's wiring in `cmd/rock-solid` decides what a start adopts, the order of a pass, and when a mount gets its node's session after a restart or a resume; the seeded runs copy those decisions by hand and the copies drift, so a resume order fixed in the loop had to be fixed again in a run's copy. The loops and drivers meet some faults only in real processes (a stop and continue, a fork beside open sockets, a starved disk), and their own tests run one driver alone. The soak found bugs of both kinds, each only once the one before it was fixed. So the wiring becomes a machine in `internal/node` that the node and mount runs drive, leaving `cmd/rock-solid` its syscalls; and a seeded episode runner puts every driver through short real-process episodes of one fault each, replaying the fault's schedule rather than its outcome. A failing episode becomes a seeded test in the lowest layer it reaches. Among the machines, per-component seeded runs miss bugs that lie between components and configurations no run draws: in 2026-12 one new run combining mounts, grants, Raft, the chunk store and faults on small disks found two crash-replay data bugs, a replica that halted for good and a hang, all past every other run. So the simulator gains one whole-cluster run that draws its faults and configuration per seed (swarm testing); every run checks liveness after its faults stop, not safety alone; the storage engine's accounting, which no TLA+ spec covers, is crashed at every write point against a reference (CrashMonkey's method); and seeds are swept continuously into a ledger. Each release also keeps samples of what it encodes, so the next decodes them and the old decoders read the new ones, as it keeps disk images. Its rate of new bugs is [the measure of stability](#the-seed-sweep). The items are in [Phase 6: testing](../checklist/phase-6-testing.md).

## The simulator

All nodes, disks, clients and the network run in one goroutine from one seeded random number generator (`internal/sim`, itself sans-IO). The simulator drops, delays, reorders and duplicates messages, partitions the network, crashes, restarts, reboots and pauses nodes, and runs each node's clocks at rates of their own. Every seeded property test, one whose property must hold seed by seed, takes its seeds from one place (`internal/sim/seeds`): a few under `go test ./...`, thousands under `scripts/seeds.sh`, which splits each test's seeds across processes and which continuous integration (CI) runs on every push, and one when replaying.

The simulated network delivers each direction of a connection in order, as TCP does and as a primary's sends to a member rely on, so messages reorder only across connections; each takes a seeded delay plus any one-way queueing a test sets, and a duplicate arrives right behind its original. A lost message breaks its connection: everything after it is lost until one `PeerLost` at each end, or never, in runs that check the core keeps its own deadlines, as the [TCP driver](modularity.md#runtime-in-go) behaves. A crashed process's sends still arrive, as its kernel would send them; a reboot, standing for a power loss, loses them. The network enforces the [driver contract](modularity.md#modularity-sans-io-core-pluggable-drivers)'s buffer ownership and reports a machine that frees a send's buffer early.

Each node's clocks are a model in `internal/sim/clock`, shared with the event loop's stepped tests, at the bounds [Lease time](epochs.md#epoch-changes-and-failure-detection) assumes: the raw clock within ±4%, fixed per node per seed and stepping once by up to `lease_drift / 2` after `rate_window`, `CLOCK_BOOTTIME` slewed from it by up to ±22.6%, and a reboot restarting them near 0 at a changed rate. A pause stands a node still in each of the ways the [VM pause spike](spikes.md#appendix-vm-pause-spike) measured, and every simulated loop pass runs `core.Resumed` over the node's readings.

The scheduler offers every pending completion, delivery, due timer, client operation, crash and restart as a step, completions in any order, and jumps time only when nothing else is pending, so an idle hour costs one step. A write's blocks reach the disk's volatile state when its completion is taken, not when it is issued, and an unlinked flush covers only writes completed before it runs. It delivers stale `Timer` events, which the driver contract allows, and a machine reports an event outside its contract as data, never a panic.

### The simulated disk

The simulated disk models:

- loss of unflushed data on crash: each unflushed block write lands or not on its own, in the order it was executed, so a crash can leave holes (a lost write before one that landed) and can keep an older write to a block without the newer one; a write still in flight is decided the same way. That is stricter than Pebble's crashable filesystem, whose kept block always holds the file's latest contents, and RocksDB's `FaultInjectionTestFS`, which keeps a prefix of each file's unsynced data;
- torn writes: only some 512 B sectors of a block land, since the [NVMe flush spike](spikes.md#appendix-nvme-flush-spike)'s drive is power-fail atomic for 512 B only, and a segment header, which fits in one sector, lands whole or as it was;
- injected errors, chosen by action kind, block range, action index and a seeded probability, as Pebble's `errorfs` chooses them: a failed write or trim, which leaves its blocks undecided, a failed flush, which leaves every unflushed block undecided for a later flush or crash to land, a failed read, which fills nothing the caller may trust, and a read that completes with a changed byte, as RocksDB's fault injection returns damaged buffers, which only checksums catch;
- silent bit flips over durable blocks, and misdirected writes, which land whole at another block. A misdirected record is never replayed at the wrong place, and at its own place recovery applies the tail rule; an acknowledged last record misdirected on a single disk is lost undetectably, so the single-disk "acknowledged writes are readable" invariant excuses exactly the writes the disk reports misdirected, and with replicas nothing is excused;
- TRIM: a segment header behind a discard reads as zeros, as the driver writes it; the rest of the range reads as zeros or as before, chosen per trim, and a trim is volatile until a flush;
- fail-slow: a disk 100x slower that never errors. The scheduler keeps one clock, so a slow disk delays other disks' completions as much as its own, and a comparison between disks' latencies is tested on the figures primaries report rather than in a simulated cluster;
- hangs: every action on a disk stays uncompleted until it is released, while its node and loops run.

A failed write or flush is final for the open log: nothing after it is acknowledged, and the node runs recovery again rather than retrying the flush. Besides random seeds, a short workload with a checkpoint, a compaction and a cleaner pass is crashed, and separately failed, at its k-th disk action for every k, with no, half and all unflushed blocks landing, and recovery itself crashed before each of its writes and flushes, as Pebble's `TestErrors` and `TestDBCompactionCrash` do, so rare actions such as a manifest piece, a superblock copy or recovery's own header zeroing are never left to chance.

Group commit decodes each record it is about to write and asserts that it holds exactly the submitted items, so an encoder bug fails in the round that made it instead of in a later recovery. The LSM tree does the same for runs, as RocksDB's `paranoid_file_checks` and `force_consistency_checks` do: a flush decodes every piece it built, a merge checks its output's key order against its inputs, and the run list stays ordered by sequence number. Both are settings (`Check`) that the packages' tests and the simulator turn on and release builds leave off; a setting rather than a build tag, as Pebble's `invariants` tag is, so the simulator chooses per run with the same binary. The cheap checks stay on in release builds ([The LSM tree](lsm-tree.md#the-lsm-tree)): entry counts on every flush and merge, and a CRC32C of every in-memory piece a merge reads or a flush rewrites, one pass 3.8 to 5.1% of the merge's CPU in the [metamorphic testing spike](spikes.md#appendix-metamorphic-testing-spike), and the two the tree makes 12% of its own, faster merge on arm64.

## Debugging a failing seed

A failing seed prints the one-line `go test` command that replays it and, for a test with an ops file, the ops reduced to a regression case. A run that registers a state dump follows the failure with it, the same bytes for the seed: the mount runs of `internal/fsclient` print every node's pending messages, timers and disk actions and each daemon's requests, reads, sessions and handles beside its kernel's; a failure on one inode lists, ahead of that state, the processes' last 50 operations on it (client, call, arguments, errno, invoke and return times), inodes printed as `0x` hex as in every message; and `-seeds.dump-at <step>` logs that state at any step.

The node runs of `internal/node` keep every node's [facts](operating.md#node-facts), built as a node's admin port builds them, once a simulated second for the last five seconds and at each of the last five stores' stops, on passing runs too, since the seconds before a failure, or a store's state as it stopped, can't be built after it. They look for the first sight of a broken invariant at every step for one the run records as it sees it (`sim.Invariants.Record`) and at each snapshot for the rest, which walk stores and histories; a node down or paused leaves a `node-<id>.down` saying which. A run that fails, or whose call stays held past its bound, writes those snapshots (each stop's named with the store that stopped and why), the first sight's facts and the failure's to a temporary directory named for the test and seed, kept when the test fails, and names it with the `rock-solid status --from` and `facts --diff --from` commands that read it as they read a cluster. Building them changes no step of the run.

The dump holds operator facts only. An agent that debugged a seed with temporary prints and reruns asked each time for a fact the operator lacks too, so a fact a failed seed needs is added for operators, and both get it.

## The seed sweep

Past the gate's seeds, the sweep runs `scripts/seeds.sh` at the head of main over ranges of seeds, in three lanes whose ranges are disjoint, every lane behind gates and agents' runs ("Who runs first" in [Consistency checks, real clusters and CI](testing-clusters.md)). `SEEDS_RANGE=k` runs seeds k·n to k·n+n−1 of each test of n seeds, so a slow test keeps the share of time its count gives it, where one `SEEDS` for every test would spend the run on the slowest; range 0 is the gate's.

| Lane | Runs | Ranges from |
| --- | --- | --- |
| Hosted | `.github/workflows/sweep.yml` every half hour, a range split across at most six hosted jobs | 1 |
| Night | `sweep-night.yml` on a machine lent at night: `scripts/night-runner.sh` registers it as the runner labelled `night`, run 22:00 to 07:00 or whenever its owner starts it, under a memory cap, with processes sized from its free memory. A run is queued every half hour, so the runner finds work whenever it comes online; no gate or other runner waits on it, a run queued while it is off is replaced by the next, and a range it did not finish is swept again at a later commit. The project's other self-hosted runners never sweep | 2²⁰ |
| Fleet | The idle cores of every machine we have, in chunks of a quarter hour sized to them, recorded from the M4 Pro ([The testing fleet](testing-fleet.md)) | 2³⁰ |

While the M4 Pro's two runners (Linux, in its Lima VM `rs-ci`) are up, the gate sends them a few of its model jobs ("Continuous integration" in [Consistency checks, real clusters and CI](testing-clusters.md)).

**Which range.** `tools/sweep` picks the range from `ledger.tsv` on the branch `sweep-ledger`: the lowest of its lane that a run failed or cut short, else one past every range of the lane. A range is not swept again once a row of it passed, while it failed on a test an open sweep issue tracks (it would fail there again until the fix), or at a commit it already ran at, since a seed replays the same run until its package or a dependency changes. A part runs every test of its range past a failing one, so a failure costs only that test's later seeds. The range's ledger line (commit, range, seeds, jobs, CPU minutes, result and each failing test and seed) is written before any issue, so no range runs twice at one commit. Runs of one lane never overlap, and the lanes' ranges are disjoint, so two runs never pick the same range; a push the other lane beat takes the ledger again and adds the same line.

**A failing seed** is replayed twice on its runner first, and a seed that does not fail both times is marked as pointing at non-determinism. A failing test opens a GitHub issue, or comments on the one for that test and commit or else on an open one for that test, with its replay command and, for a node run, its `rock-solid status --from` output; the dump itself is an artifact of the run. A new issue is labelled `needs-triage`, and the fleet loop on the Mac classes its seed by the model ([Triage of a failing seed](protocol-models.md#protocol-models)). Once a day `.github/workflows/retriage.yml` runs `scripts/retriage.sh` at main for every open sweep issue and comments whether its seed and a fresh range still break the same rule; nothing closes an issue but its fix.

**The measure of stability** is new bugs per thousand seed-hours of the sweep, which must fall while the sweep grows; a level rate means a class of bug the runs do not reach. `scripts/sweep-rate.sh` prints the seed-hours swept and the new failing tests per thousand seed-hours by week. While the sweep still finds new failing tests, its issues come before new features, whichever commit a failure came from: the gate's fixed seeds find almost nothing new, and a bug found now is cheaper than one built on.

## Planted bugs

The simulator proves itself on a protocol whose bugs are known. `internal/sim/toy` is a primary-backup protocol on three nodes: the primary writes each value to its disk and both replicas', resends until one replies, and acknowledges once the value is durable locally and on one replica; every message carries the primary's incarnation. Its invariant, checked after every step, is that every acknowledged value is durable on at least two disks. A setting plants one of two bugs: acknowledging once only the primary's copy is durable, and taking a reply to an earlier incarnation's write as one to the restarted primary's write of the same sequence number, which only a primary crash with that reply in flight exposes. Each bug must be found within the seeds every commit runs, its failing seed must replay to a byte-identical trace and the same failing step, and the fixed protocol must pass the same seeds. The toy is a sans-IO package like the others, allocating nothing per event.

## Metamorphic runs

An index must read the same whatever its internal choices, so `internal/lsm` and the chunk index have a metamorphic test, as Pebble's (`internal/metamorphic`). A seed generates one ops file of writes, removals, range removals, gets, floors, scans and point-in-time views, with flushes, failed checkpoints, compactions and restarts as ops, keys reused so ops collide. The ops run under a list of option sets, each pushing one choice to an extreme: piece size, flush and compaction cadence, merges held, stepped, concurrent or restarted, run filters off or always answering "maybe", the scan's merge, failing flushes, and range removals replaced by point removals. Each run writes one history line per op, and the histories must equal each other and a map model's. One runner, `internal/sim/metamorphic`, serves both indexes. A failing seed is reduced to the fewest ops that still fail, and the reduced ops file becomes a data-driven regression case under `testdata/` that names any plant that found it. In the [metamorphic testing spike](spikes.md#appendix-metamorphic-testing-spike), two of five planted bugs showed only under the option set at an extreme.

## Simulated FUSE clients and kernel transcripts

Simulated FUSE clients (`sim.Mount`) are the kernel side of a mount as `fs/fuse` of Linux 6.18.44 runs one, speaking to the daemon only in `/dev/fuse` frames: a page cache that refills on reads, direct I/O fixed at open, `keep_cache`, attribute and entry timeouts, `auto_inval_data`, mapped pages that are not revalidated, and the attributes a write past the cached size makes the kernel discard. Its processes' operations go to the history recorder, and the file-level check of layer 3 reads them.

### Kernel transcripts

Not built yet ([Phase 6: testing](../checklist/phase-6-testing.md), Kernel transcripts for the simulated mount); until it is, only the posix workflow's real-kernel runs catch a misreading. `sim.Mount` was written from one kernel's source, and a misreading of it passes every simulated test, so recorded transcripts of real kernels will check it. A harness will boot each kernel of the [matrix](#testing-strategy) in a virtual machine, mount the daemon, run scripted workloads (a `pjdfstest` subset, a seeded one-client `fsx`, the coherence spike's two-mount cases as two nodes), and record each system call with its result and every `/dev/fuse` frame each way. The transcripts will be committed as fixtures. On every commit a check will replay each workload's system calls through `sim.Mount`, with the `INIT` flags its kernel negotiated, against the daemon's machine, and compare the requests the daemon gets and the results the calls return with the kernel's, node and request IDs mapped. A mismatch is a wrong model for that kernel: `sim.Mount` is fixed, or the difference becomes one of its settings per kernel. What a kernel may do in an order of its own (readahead, batched `FORGET`s, a `RELEASE` after the close returned) is a comparison rule beside the checker, each with its reason, as the trace-mapping rules are. The VM runs will record again nightly and whenever the matrix changes, so a kernel that changes behaviour shows as a changed fixture. Fixtures, rather than VM runs on every commit, keep the check seeded, seconds long and runnable on any machine; the simulator's own runs stay where they are, since a VM run is neither seeded nor fast.

## Faults the runs inject

Each area's runs inject, beyond the network, clock and disk faults above, each landing at the step the protocol is least ready for:

- Coherence: recalls lost, delayed or crossing an owner failover; clients paused past their lease; an evicted node that still renews; racing opens of an Exclusive file; leader transfers, fences reaching some primaries late, and control-plane failovers, deposed leaders and stalls past `session_lease` while sessions renew; a client that reaches the control plane but no owner; a daemon crash with requests unanswered, then their resend, a dead daemon's write landing after its successor's reissue among them.
- Placement: an old primary partitioned with clients on its table; a disk that stops completing while its node heartbeats; interval changes faster than peering; members removed and re-added, reformatted, swapped or cloned under an old ID, flapping, or returning around `refill_after`; refills and moves whose members fail mid-recovery, below `min_live`; a primary restarted or paused around `node_down_after`, and the control-plane leader or every voter paused past it while the storage nodes report; a chunk counter near its limit; a PG split under load; lease clocks at the bounds of [Lease time](epochs.md#epoch-changes-and-failure-detection), suspends and VM stops around a lease; crashes during peering or within a granted lease; unaligned writes from two nodes into one block across a primary change; a merge's base block failing its checksum.
- MetaStore: a quiescent leader partitioned from one follower or suspended past its lease; leader transfers and configuration changes under lease reads; a voter replaced while another is down or returning mid-swap; groups campaigning together after a leader's crash; elections with transactions in flight, which their callers resend.
- Redundancy: crashes and disk losses mid-encoding, mid-return to copies and mid-recovery; PGs below `min_live`; losses beyond what a pool survives.
- Freeing space and a full pool: crashes mid-purge or mid-truncate, before the punch of a partial block; a purger losing its term with a punch in flight or repeating its `Txn` after an election; unlinks and truncates racing other nodes' writes; space grants lost, delayed or outlasting a control-plane failover; a refill onto the fullest disks while grants are out; block writes held until space is freed; a write crossing from a granted chunk into a refused one.
- Snapshots and pool moves (phase 11): a node that never acks the pause; a coordinator crash between pause and resume; a shard leader change at the cut; deletion while a clone reads through or flattens; a crash mid-copy; snapshots cut while a purge runs or a volume overwrites near full.
- On-disk format: crashes during cleaning, compaction and flushes, and between a cleaner copy and its apply, a run and its manifest, or a freed segment and the header naming the freeing manifest, with TRIM run, not run, or reading as ones; a torn tail record holding chunk writes and Raft entries; a lost chunk index rebuilt from the log. The disk log's crash and corruption cases are ported from RocksDB's log tests (which keep LevelDB's) and etcd's write-ahead log tests, each naming its source and commit.

### Faults each seeded run family draws

What the generators reach today, so a bug class a review found by hand points at the cell no seed fills. "Crash" is a process kill (clocks run on) and a reboot (clocks restart); "stop" a pause in any of the clock model's ways; "slew" `CLOCK_BOOTTIME` changing within ±22.6% of the raw clock during a run, which reaches lease overlap only where a lease is long enough that `ResumeThreshold` does not cover 22.6% of it (the 10 s session lease, not the 4 s primary and leader leases). Reordering is across connections in every run, as the network model gives; no run reorders within one. The missing cells that matter are items in [Phase 6: testing](../checklist/phase-6-testing.md).

| Run family | Crash | Partition | Stop | Slow disk | Disk fails | Disk full | Wiped, same ID | Slew | Mixed versions | Duplicates |
|---|---|---|---|---|---|---|---|---|---|---|
| Chunk store fault runs (`TestReplicatedWritesSurviveFaults`, the detector runs, `storetest`, give-ups) | yes | yes | yes | the replicated fault run, one seed in 3, 2 to 100 times; a hung disk in the detector runs | yes | small members | reformat on a failed log | the detector's noisy runs and the write-limit run | no | no |
| Replica and peering runs (primaries, reads, chunk clients, left members, refills) | yes | yes | yes | no | some | refill runs; the read runs, one seed in 3, a small disk a filler client fills in a third of those | primaries run | yes | no | no |
| `internal/fsclient` mount, lock and adoption runs | yes | yes | yes | no | injected chunk errors | refused flushes | no | the mount, truncate and adoption runs, whose daemons hold their session lease as a `lease.Holder` on both clocks; the lock run has no clocks | no | no |
| `internal/meta` open, read, purge and session runs; `internal/raftshard` voter runs | yes | yes | yes | no | Raft disk runs | grants run | the voter replacement run, half its seeds: the removed voter's node restarts on a wiped disk and must never lead | yes | no | Raft runs only |
| `internal/loop/looptest` stepped loops | yes | no | yes | no | some | some | no | the loop, clock, round and shard runs | no | no |
| `internal/node` runs (failovers, audit, purge, write-back, resume) | yes | yes | yes | one seed in 3, 2 to 100 times | the dump runs only | write-back run | the failover and audit runs: a storage disk in one seed in 3, back as a new disk; a voter's in one in 4, which asks its peers and stays fenced | yes | no | yes |

## Invariants

Each is registered by name, as its component is built, in the run's invariant checker (`sim.Invariants`), most specific first, so a bug that breaks several is named by the one closest to it. A check point follows every step unless a component's tests set another cadence. The chunk store checks whenever its simulated disk goes quiet and after every recovery: its invariants concern what the store holds, which a quiet store still shows, and comparing every read after every disk action would read the whole store once per action. An invariant about a moment, such as two primaries serving at once, needs a check after every step, because the violation can end before the run goes quiet. No check shares the code's own bookkeeping, so a bug cannot hide in both: the byte-range oracle is a plain model of the bytes each acknowledged request sent; the reuse check decodes the manifest a durable header names from the records written, as recovery would; and a cleaner victim's cost is the blocks its rewrites wrote, each run charged in full to every victim it spans, never the guard's own estimate.

- every acknowledged write is readable, and no read returns a version that is later lost;
- every read returns exactly the bytes of the acknowledged writes and punches applied in version order, checked against a byte-range oracle, live and at every snapshot, and no version peering keeps follows a dropped version of its chunk;
- no read returns a version before it commits, and no two members hold different data under one version;
- no PG serves reads from two primaries at once, no two replicas of a shard serve lease reads at overlapping times, a read's answer over the wire holds every `Txn` acknowledged before the read was sent, no member logs a write tagged with an earlier interval of its PG than its table's, and no write tagged with an interval completes after a later interval of its PG has activated unless that interval kept it; no write is acknowledged on fewer than `min_live` disks, a member in `maintenance` counting as one; no step check trips between two nodes neither paused nor rebooted, and each such pair holds a lease within `rate_gap` plus two round trips of first contact; once membership stops changing, every PG whose current interval has at least `min_live` live members on running nodes activates it;
- no write is refused for its interval while its PG's interval has not changed, no acknowledged version is ever dropped, and no version an activated interval kept is dropped later;
- no disk ID names two log IDs, and no log ID is up under two disk IDs;
- a truncated or punched range reads as zeros, an extension never exposes a byte a truncate cut off, no byte a truncate or unlink cut off is non-zero on disk once its purge has run, a purge rerun after a crash fails no punch, and once a purge settles, no chunk of a deleted inode or volume remains outside what snapshots hold;
- every chunk reaches its pool's redundancy (copies, or all `data + parity` shards) within the pool's failure-domain rule once recovery settles;
- an encoded version becomes readable, and copies are dropped, only after all its shards are durable;
- a chunk with fewer surviving copies or shards than it needs returns an error, never wrong data;
- at most one lock holder per lock; at most one writer per RWO volume;
- no file's `mtime` goes backwards except by an explicit `utimensat`, whatever the writers' wall clocks show, neither as stored nor as one node reports it, across entering and leaving WriteShared;
- no client reads stale data from a file in WriteShared mode, no session is fenced while its client's own lease still runs, no fenced session's write is applied, every write of a fenced lock holder that completes is ordered before every write of the next holder, and a dead client's locks are free within `session_lease` on the leader's clock plus one heartbeat interval while the leader holds its lease and has measured the client, `dead_wait` instead when it has not, or once an unreachable storage node is marked down;
- a replayed mutating request returns its first final result and changes nothing, and an internal transaction repeated after an election changes nothing it did not read;
- an orphaned inode is never freed while a live session has it open;
- a snapshot holds every write acknowledged before its cut and none issued after, in both data and metadata;
- a frozen version is never dropped, and the cleaner never frees a block, while the live version, a snapshot or an unflattened clone needs it;
- every cleaner pass frees more segments than it fills, every metadata victim frees more than its rewrites write, and no segment is reused while it holds a live block, or a piece, run or record that the newest manifest named by a durable segment header needs (a record after its replay points); after every recovery each chunk segment's live count in the usage table equals the blocks the index's records there refer to, each pool's live blocks are the blocks its maps refer to, every chunk slot in use is referred to by a map, a pending slot write or a free queue, and the log opens its next segment past every open sequence a segment header of this log on disk holds, so open sequences stay unique and increasing;
- a cleaner move is applied only where a map still points at the location it copied from, live, in replay and in a rebuild, so a write that lands during cleaning is never replaced by the older copy;
- a disk that is full except for its reserve can still finish a checkpoint, a merge step and a cleaner pass, and the bytes held beyond the manifests never exceed the reserve;
- no ordinary write fails with `NoSpace` while the cleaner has a victim;
- a flush under a space grant is never refused for space, and on every disk of a pool (1 + k) times the grants outstanding, plus the flushes not yet in fill reports, never exceed the gap between the larger of its fill and `write_limit` and its log reserve;
- a disk passes `write_limit` only through granted flushes, overwrites of blocks it holds live and unshared, punches and recovery;
- a PG whose copying has made no progress for `stuck_after` makes its pool `Stuck`, and a node reboot changes no capacity figure;
- every failed write the daemon acknowledged reaches each handle open on its file at the time, once, at its next `fsync` or `close`;
- no block write that needs new space completes with an error while the pool is full, unless an operator failed it;
- a chunk index rebuilt from the log equals the one recovered from its manifest, replay rebuilds every map and record count the store held, a chunk's live map never holds two entries for one block, and a shard recovered from its manifest and log equals its state before the crash;
- at most one Raft leader per shard per term, a committed entry is never lost, and a replica keeps its term and vote across a crash;
- no node's table epoch or PG interval number goes backwards, no PG's last activated interval goes down, every activation a table records happened, and no two writes of a chunk get one version.

## Crash oracle

As RocksDB's crash test does with its expected state and trace, the simulator keeps (`sim.Oracle`), per disk, the state every index had at the last acknowledged LSN and the records written since, in LSN order. After a crash, recovery reports an LSN between the acknowledged one and the last in flight; the oracle replays its trace to that LSN, and every index on the disk, the chunk index and each shard replica, must equal the result, with no hole. The oracle's state is independent of replay and of the index: the harness decodes each round from the write as it goes to the disk, with each segment's open sequence taken from the write that opened it rather than read back, and checks every decoded entry against the item submitted under its ticket, so a codec bug the oracle would share with replay still fails. Every ticket resolves: when a log is dropped at a crash, and at the end of a test, each ticket has been answered `Durable`, `InDoubt` or `Failed` exactly once, or its item is still queued or in flight. The real-disk crash test keeps its oracle in a file its driver writes outside the process it kills, and since the chunk store orders changes only within a chunk, it checks a prefix per chunk; a `kill -9` leaves the page cache and the drive's cache intact, so it tests rounds in flight, not a power cut ([build checklist](../checklist/README.md), Crash tests on real disks).

## Driver tests

The event loop and the drivers cannot be sans-IO, but most of what they decide is made from what a pass reads, so they are tested in four tiers ([driver testing study](../../studies/driver-testing/README.md)):

| Tier | Runs | Covers |
| --- | --- | --- |
| Stepped | Every commit, seeded; the io_uring cases on a host or in a container that allows io_uring | `internal/loop/looptest` puts a stepped kernel behind the [kernel seam](modularity.md#runtime-in-go): `Wait` polls the loop's real descriptors with `poll(2)` without blocking, so the tier runs on macOS too; `Clocks` reads the simulated clock model, and scripted jumps (a suspend, a slew, a VM pause, the next deadline) land inside `Wait`. The scheduler steps many loops and their worker jobs in a seeded order over real AF_UNIX socketpairs, which deliver inside the writer's call (`net/unix/af_unix.c`); kernel I/O still under way is waited for without advancing scripted time, so no deadline fires while a segment crosses loopback. A seed gives the same results and per-loop event order, and traces name connections by loop-assigned IDs, so two runs' traces are `cmp`-equal; over io_uring and TCP only pass boundaries can differ |
| Real kernel | Every commit in the gate workflow, natively on Linux, or in a container whose seccomp profile allows `io_uring_*` (Docker's default refuses `io_uring_setup`); `scripts/gate-branch.sh` runs those of the packages a branch affects in Docker on macOS. The FUSE mount's, which need root, in the posix workflow (`scripts/fuse-review.sh kernel`), on a gate push that changes the mount's code and nightly. Under CI (`CI=true`) a test missing what its job provides fails rather than skips (`internal/testenv`): io_uring, java and the TLC jar, and root for a mount test given `RS_FUSE_DIR` | Mounts through `/dev/fuse` served by the frontend and by `rock-solid node`; syscall counts per pass, allocations and goroutines under 1,000 connections; a loop that really blocks and wakes; no false `Resumed` from stalls under CPU throttling; the timerfd's clock and absolute deadline; the io_uring ring on a file-backed disk; TCP errors made on loopback, and, as root in a network namespace of their own (`scripts/net-faults.sh`, by hand on the box), the network suite under `netem` loss and delay, a silent drop, a reset mid-frame and a reader that stops; cgroup sizing under `docker run --cpus=2.5`. These tests assert counts, orderings and lower bounds, never exact timings, as TigerBeetle's IO tests do |
| VM, nightly | The [VM pause](spikes.md#appendix-vm-pause-spike) harness on QEMU and Firecracker | The VMClock rows with the real marker, a wall-clock step, device-mapper targets |
| Process episodes (not built) | Planned: on a push to a gate branch that changes a loop, driver, frontend or `cmd/rock-solid`, and nightly; as root on Linux | Three to five daemons in network namespaces on one host, each seed to draw one fault and its timing (`SIGSTOP` and `SIGCONT`, `kill -9`, a partition, a stalled or `fsync`-starved disk, a fork/exec storm); the soak's checks, nothing hanging once the fault heals, and each daemon's trace rings against the driver contract. Every driver will run the same seeds; a seed replays the fault's schedule, not its outcome ([Phase 6: testing](../checklist/phase-6-testing.md), A seeded episode runner for real processes) |

The stepper differs from production in three ways, each covered elsewhere. It runs one goroutine, so the inbox gets a stress test under `-race` with real producers and a consumer loop that really blocks. Its clocks are scripted, so the clock slew and VM pause spikes measured what real clocks do and the VM tier keeps checking it. It never sleeps, so a stepped loop that calls `Wait` to block while `Pending` reports work fails the test at once, and the real-kernel tier covers wake-ups that really sleep. The drivers' pure pieces, building io_uring submission entries, decoding completions and the frame codec, get table tests and fuzzing rather than a fake.

`testing/synctest` is only for goroutines off the data path that wait on channels, `time.Sleep`, Go timers or `context` deadlines and make only syscalls that return at once: worker retries, the CSI server's timeouts, the daemon's restart deadlines. It fakes only the `time` package, and a goroutine inside a system call such as `epoll_wait` keeps its bubble's clock from moving, so it can test neither a loop nor a goroutine that blocks in the kernel.

## Map

| What | Where |
| --- | --- |
| The simulator: scheduler, network, disk, `sim.Mount`, invariants, crash oracle | `internal/sim` |
| Seeds per test, sharding, `-seeds.dump-at` | `internal/sim/seeds`, `scripts/seeds.sh` |
| The clock model | `internal/sim/clock` |
| The planted-bug toy protocol | `internal/sim/toy` |
| The metamorphic runner | `internal/sim/metamorphic` |
| Stepped event loops | `internal/loop/looptest` |
| Skip on a laptop, fail under CI | `internal/testenv` |
| Encoder checks (`Check`) | `internal/disklog` (group commit), `internal/lsm` |
| The sweep: ranges, ledger, issues | `tools/sweep`, `.github/workflows/sweep.yml`, `sweep-night.yml`, `retriage.yml`, `scripts/sweep-rate.sh`, `scripts/retriage.sh` |
| Real-kernel and process tiers | `scripts/fuse-review.sh`, `scripts/net-faults.sh`, the [driver testing study](../../studies/driver-testing/README.md) |
| Items still to build | [Phase 6: testing](../checklist/phase-6-testing.md) |
