# Modularity: sans-IO core, pluggable drivers

All protocol and replication logic, including the coherence protocol, is written as pure state machines that take events and return actions. They never touch real I/O, so the simulator can stand in for every driver, one seed replays a whole cluster run, and every input/output (I/O) backend is swappable. The shared types live in `internal/core`; the chunk replica's entry point is:

```go
// OnEvent fills out, which the caller owns, resets and reuses, so a call allocates nothing.
func (r *Replica) OnEvent(ctx *core.Context, ev *core.Event, out *ReplicaOutput)
```

Each machine's output type holds its actions plus what it asks of its host, such as the replica's request for a newer placement table. `Context` carries the time on both clocks (`Now` on `CLOCK_BOOTTIME`, `Raw` on `CLOCK_MONOTONIC_RAW`, 1 tick = 1 µs) and the driver's buffer pool. An `Event` is a received message, a lost peer, a disk completion, a timer or `Resumed`; an `Action` is a send, a disk read, write, flush or trim, or a timer to set. Both are tagged structs, not interfaces, so passing one never allocates.

**One event's trip.**

1. A driver's descriptor becomes ready: a socket, a disk ring's eventfd, the timerfd or the loop's inbox.
2. The [event loop](#runtime-in-go) that owns it turns what is ready into `Event`s and calls `OnEvent` of the machine that owns each one.
3. The machine updates its state and fills its output with `Action`s; it never blocks, and records what it waits for under an `IOID` or `TimerID`.
4. The loop hands the actions to the drivers: frames to send, disk I/O to submit, timers to set.
5. Each completion comes back as a later `Event` naming that `IOID` or `TimerID`, and resumes the machine.

In the simulator, the scheduler plays the loops and drivers, so the same machines run against a simulated disk, network and clock.

**Promises.** A sans-IO machine's behaviour is a function of its seed and the events it is fed, so one seed replays a run; any driver that keeps the [driver contract](#driver-contract) can stand in for another without a change to the core; and peer or disk input, however wrong, never crashes a machine.

### Rules for state machines

- **No allocation per call.** `OnEvent` fills an output the caller owns and reuses, and hot-path structs are filled in place rather than built as temporaries and copied: a frame literal copied into a slice cost 534 ns, filled in place 177 ns ([codegen spike](spikes.md#appendix-go-and-rust-codegen-spike)).
- **Time comes in, waiting goes out.** A machine reads time only from `ctx.Now` and `ctx.Raw` and never blocks. `Resumed` says the node may have stood still; a machine that holds no lease ignores it, emitting nothing and keeping its deadlines and rounds in flight.
- **Deterministic.** No goroutine, channel, `select`, `sync` or `sync/atomic`; no clock, `os`, `net`, `syscall` or `unsafe`; no `range` over a map, which Go randomizes on purpose and which would shape the order of emitted actions. Randomness comes only from a seeded `math/rand/v2` source the machine owns. In the simulator each machine's source is forked from its node's, and each node's from the run seed, in creation order (`Rand.Fork`), so a draw added in one machine shifts no other machine's stream.
- **Errors are data.** A corrupt message or a failed disk is an event to handle. A panic is only for a broken invariant of the machine's own state, never for peer or disk input.
- **Protocol logic lives in the core**, even when only one frontend uses it today: who may cache, when to recall, what is fenced. A frontend only translates between FUSE, ublk or S3 requests and events and actions.
- **Tested by feeding events.** Unit tests feed events and assert on the returned actions, with no mocks. A new machine registers its invariants with the simulator's checker in the same change, and a new protocol is modeled in TLA+ before it is written ([Testing strategy](testing.md#testing-strategy)).

A `go vet` analyzer, `tools/sansio`, enforces the deterministic rules in every sans-IO package: everything under `internal/` except `loop`, `driver/…`, `frontend/…`, `csi` and `testenv` ([package layout](#package-layout)). Test files may read their `testdata`. The loop and driver packages get a narrower rule set of their own ([The kernel seam](#a-pass-and-the-kernel-seam)).

### Drivers

A driver executes `Action`s and feeds back `Event`s. Chunk data, Raft logs and indexes all live in the [disk log](on-disk-format.md#on-disk-format), so the disk driver is the only code that touches storage:

| Slot | Default driver | Opt-in fast driver | Test driver |
| --- | --- | --- | --- |
| Disk | `io_uring` on a file or raw device | SPDK on a dedicated NVMe drive | Simulated disk with fault model |
| Network | Kernel TCP | RDMA (real ConnectX or Soft-RoCE); DPDK as an experiment | Simulated network |
| Clock and timers | `CLOCK_BOOTTIME`, which counts through suspend, and `CLOCK_MONOTONIC_RAW`, which no time daemon slews, read together each pass for [lease time](epochs.md#epoch-changes-and-failure-detection), with the VMClock disruption marker where the VM has one; timers on `CLOCK_BOOTTIME` | Same | Simulated time: per-node oscillator drift, time-daemon slews, suspends and VM pauses, which the event loop's own tests take through its [kernel seam](#a-pass-and-the-kernel-seam) |
| Frontend | FUSE client; ublk + CSI driver | NVMe-oF/TCP for remote block clients | Simulated clients with a model page cache that record histories |

### Driver contract

The [bypass-drivers spike](spikes.md#appendix-kernel-bypass-drivers-spike) showed that SPDK and RDMA fit this slot only if the first three rules hold from the first (default) driver; the [open-loop latency spike](spikes.md#appendix-open-loop-latency-spike) added the fourth. Every driver passes the shared suites that check them: `internal/chunkstore/storetest` for disks and `internal/loop/nettest` for networks, each run on the simulated driver and the real one.

- **Data buffers come from the driver's pool, and the core frees them.** `IOBuf` is a handle into a pool the driver provides, never a heap allocation: SPDK can only DMA from SPDK-registered memory and RDMA only send from registered memory, one stray buffer breaks a whole RDMA connection, and registering per I/O costs as much as the I/O. The pool has an explicit size: without hugepages, vfio limits SPDK to just under 256 MB of DMA memory, so the SPDK pool defaults to 128 MB. An exhausted pool is an outcome the machine handles, typically by retrying on a timer, never a panic or a fallback to the heap. Control messages up to 256 bytes go inline and need no buffer.

  The core allocates with `Alloc` for buffers it overwrites or `AllocZeroed` for clean memory, and frees every buffer, including the data a `NetRecv` delivers. A buffer named in an action stays with the driver until the action is over:

  | Action | The driver is done with the buffer when |
  | --- | --- |
  | `DiskRead`, `DiskWrite` | its `DiskDone` arrives |
  | `NetSend` of a request | the peer's reply to it arrives, or `PeerLost` for that peer; a buffer sent more than once, as a resent request is, may be freed on the first answer to any of its sends |
  | `NetSend` marked `Reply`: an answer, or a one-way message | it is sent, or `PeerLost` for that peer; the driver frees the buffer itself |

  A send reports no completion of its own, so a peer answers every request that carries data, even if only to reject it, and the core marks a send that gets no answer `Reply`; the driver never parses a frame to tell. The driver releases a send's buffer before it delivers the reply, and all of a peer's buffers before its `PeerLost`. A timeout gives up on the result, not the buffer. A buffer sent to several peers is freed once all are done with it. A driver that still reads a buffer after the core may have freed it, as a held send does, takes a reference with `Keep`, and the core's `Free` returns the blocks only once the driver's `Release`; a second `Free` still panics. `IOBuf` is a plain value (slot and generation), so the type system tracks none of this; the pools check the generation, and the simulator's poisons `Alloc`ed memory.
- **Every driver exposes a readiness fd and defaults to event mode.** A driver whose completions arrive on a ring (io_uring, an SPDK thread, an RDMA completion queue) attaches it to its loop as one of a list of rings, each an fd in the loop's epoll set with a reap that takes a budget, a submit and a waiting check; today the loop takes one, `AttachDisk`, and the list comes with the RDMA driver. A pass reaps every ring before it handles peers and clients, so RDMA receives come before client reads as the [pass order](#a-pass-and-the-kernel-seam) requires, and one loop can hold an io_uring and an SPDK disk. Each ring drains its own fd, never the loop: `ibv_get_cq_event` must read each completion event itself, and SPDK's interrupt fd is an epoll fd. `Loop.Pending` ORs every ring's waiting check, so a ring left over its budget keeps the next pass from blocking. Busy polling is a separate opt-in for dedicated cores. SPDK supports event mode on PCIe drives bound to `vfio-pci` ([SPDK NVMe interrupt spike](spikes.md#appendix-spdk-nvme-interrupt-spike)), but elsewhere silently attaches in polling mode, and a loop sleeping on its fd then hangs; so the driver reads the mode back after attach and fails the disk with a clear error unless the operator gave it a busy-polled core.
- **Network connections fail as a unit and deliver in order.** A transport error becomes one `PeerLost`, every outstanding request on that connection fails, and the driver reconnects; between two `PeerLost`s a peer's messages arrive once each, in the order sent, so a replica primary may rely on that order. The core keeps its own deadlines and never relies on transport timeouts. `SetTimer` on an armed `TimerID` replaces its deadline and there is no cancel, so a `Timer` event can arrive for a deadline that no longer matters, and the core checks its own deadline against `ctx.Now` before acting.
- **Every pass of an event loop does bounded work.** A pass reads at most a fixed budget from each connection, the bytes queued for sending are capped and stop the loop reading clients while over the cap, and output buffers are rings or compacted in place rather than grown. Without the budget, both the Rust and the Go replication harnesses ran away under overload into multi-second stalls with up to 200 MB buffered and most cores idle, Go from 30,000 writes/s since growing a slice copies it; with it, neither dropped a request up to 100,000 writes/s.

### Transport negotiation

**A pair of loops connects.**

1. Every pair of [event loops](#runtime-in-go) that talk connects over TCP first.
2. Each side's hello carries an RDMA block (queue pair number, packet sequence number, GID) when its node has a usable device and has registered its pool. A dialer that sent the block waits for the answer before sending, one round trip at connect.
3. The pair runs over RDMA only if both hellos carry the block, otherwise over the TCP connection as before. The transport is fixed for the connection's life.
4. The TCP connection of an RDMA pair carries nothing more and stays as its liveness, so its end, or a failed completion, is the pair's one `PeerLost`.

A mixed cluster thus negotiates per pair with no state beyond the hello ([RDMA spike](spikes.md#appendix-rdma-spike)).

- **Messages only.** RDMA never does a one-sided read of another node's memory, so every request still passes the owning loop's lease, version and fence checks ([Alternatives](alternatives-runtime.md#runtime-and-network)).
- **The hello is extensible from the first release** ([Hello accepts extensions](../checklist/phase-5.md#phase-5-default-drivers)): a decoder accepts one of 16 bytes or more and ignores what it does not know, so a released node that predates the block and an RDMA-capable node still talk, over TCP.
- **RDMA is never required.** The daemon loads `libibverbs` at run time from its image, which ships rdma-core's libraries and the NIC providers, so what a node needs for RDMA is the device and its kernel module, and one binary serves nodes with and without them; a missing device or memory-lock allowance (or library, outside the image) means TCP, not an error. Loading a library rules out a static binary: the daemon is linked dynamically, against glibc only. The daemon pod runs privileged, which grants the `IPC_LOCK` the io_uring driver's registered buffers already need, so RDMA's pool can be registered too.
- **Each pair's transport is reported**, and for TCP why (no library, no device, the memory-lock limit, the peer has no device, or RDMA failed on this pair), in the driver's `Status` and the node's [facts](operating.md#node-facts), as io_uring reports its fallback from fixed buffers, so an operator who bought RDMA NICs and gets TCP sees why.

### Failure classes

| Failure | Handled by | Checked by |
| --- | --- | --- |
| A corrupt message or a failed disk | An event the machine handles; never a panic | Each decoder's fuzz test; `storetest`'s disk faults |
| A connection breaks, or its peer dies | One `PeerLost`; every outstanding request on it fails; the core resends | `nettest` |
| A timer fires for a deadline that moved | The core checks its own deadline against `ctx.Now` | (no spec checks this yet) |
| The buffer pool is exhausted | The machine retries on a timer; never the heap. Log recovery holds at once a two-block header read per `ReadDepth`, a record's window per lane it finds and a chunk-sized one to check slot writes, each with a block to read it again a block at a time: 10.5 MiB at the defaults against a loop's 64 MiB pool. It refuses a pool smaller than that at once (`ErrPoolTooSmall`, naming both), as no wait would make it fit; a shortage it could wait out, possible only in a store rebuilt in place, still fails its disk until a restart. A chunk's recovery read at its source never waits on the writes it holds back: it takes its buffers from the [recovery reserve](#memory) | `TestRecoveryRefusesAPoolSmallerThanEveryLaneWindow`, `TestARecoveryFindsItsBufferInAPoolTheWritesItHoldsFill`, `TestARecoveryOfAChunkOfOneBlockWritesFindsItsBuffers`, `TestARecoveryReadFetchesAFewExtentsAtATime`, `TestOneRecoveryReadAtATimeTakesTheReserve` |
| SPDK attaches in polling mode | The driver reads the mode back and fails the disk without a busy-polled core | (no spec checks this yet) |
| Both ends have RDMA but the path carries no RoCE (unroutable GID, wrong GID index, MTU mismatch) | The side that saw the first SEND fail sends no block to that peer loop for 10 minutes, so the pair runs over TCP instead of renegotiating forever | (no spec checks this yet) |
| Overload | Bounded passes, the send queue cap | (no spec checks this yet) |

## Runtime in Go

The daemon runs the state machines inside event loops tuned to what the Go spikes measured, on one 4-vCPU cloud VM with Go 1.27.0 against the same designs in Rust 1.99.1:

| Question | Measurement |
| --- | --- |
| CPU per replicated 4K write, same epoll design ([tuned Go spike](spikes.md#appendix-tuned-go-spike)) | Go 1.21× Rust; 1.5 to 1.7× with a goroutine per connection, whatever its synchronization |
| Where that comes from ([codegen spike](spikes.md#appendix-go-and-rust-codegen-spike)) | Not the compiler. About 61% is runtime scheduling (`sysmon` retaking the P of a loop blocked in `epoll_wait`), 16% syscall wrappers |
| After tuning the runtime (codegen spike) | **Go 1.07× Rust** with `GOMAXPROCS` above the blocking loops, raw syscalls for non-blocking I/O, and memory touched before use |
| Compute-bound code ([Go CPU spike](spikes.md#appendix-go-cpu-per-operation-spike), tuned Go spike) | Go 1.1 to 1.25× Rust; PGO, `GOAMD64=v3` and bounds checks each under 3.5% |
| Rising open-loop load ([open-loop latency spike](spikes.md#appendix-open-loop-latency-spike)) | Same throughput up to 100,000 writes/s; Go's p99 knee 1.2× earlier (before the runtime tuning above) |
| `GOMAXPROCS` under a CPU limit ([GOMAXPROCS quota spike](spikes.md#appendix-gomaxprocs-under-a-cpu-quota-spike)) | Ps above the limit throttled in up to 6.5% of 100 ms periods; as many Ps as loops starves the collector and workers; loops = Go's default − 1 never throttled |
| Garbage collector ([Go memtable spike](spikes.md#appendix-go-memtable-spike), tuned Go spike) | Pauses under 1 ms. A memtable with a pointer per entry costs 23 to 35% of CPU in collection; in a Go arena 9%; as pointer-free 4 KiB pages 0% |

The rules below keep the data path near 1.07×; without them it costs 1.5 to 1.7× the CPU, a quarter of it in collection. They apply to the data path: the sans-IO packages, the event loops, the drivers and the file and block frontends' request handling. Code off the data path (the S3 gateway's HTTP handling, which [S3 frontend](block-and-snapshots.md#s3-frontend-later) explains, the CSI gRPC server, metrics, the admin API, the FUSE descriptor holder) is ordinary Go with goroutines, `net/http` and `context`. Each serial owner (a hot PG primary, a disk's commit loop, a busy shard) still reaches its throughput ceiling and latency knee somewhat earlier than in Rust, so headroom is planned per owner, from latency against offered load.

```mermaid
flowchart LR
    subgraph LOOP["Event loop goroutine (one per core)"]
        direction TB
        EP["epoll_wait"] --> SM["OnEvent of the owning state machine"]
        SM --> EX["execute actions: writev, io_uring submit, timer heap"]
        EX --> EP
    end
    SOCK["peer and client sockets"] --> EP
    URING["io_uring completion eventfd"] --> EP
    TFD["timerfd: earliest deadline"] --> EP
    INBOX["inbox: lock-free queue + eventfd"] --> EP
    WORK["worker goroutines: cleaner copies, erasure coding"] --> INBOX
    OTHER["other loops"] --> INBOX
```

*A loop sleeps only in `epoll_wait`; everything that can wake it is a descriptor in its set.*

### Event loops

`internal/loop`.

- **One loop per core**, a goroutine running `epoll` through `golang.org/x/sys/unix` on raw non-blocking descriptors, owning its shards, its disks' logs and indexes and its connections outright. Never `net.Conn` or a goroutine per connection on the data path: 1.21× Rust's CPU against 1.5 to 1.7×. A disk's log belongs to one loop; a loop with shards on another loop's disk hands that loop its records through the inbox, one batch per pass, since every hop costs a wakeup, and gets one durable notice per round back ([round driver](on-disk-format.md#on-disk-format)).
- **Connections are per loop pair, and a request goes to the loop that owns its target.** Each node publishes which loop owns each of its disks and shard replicas, and a loop connects to each peer loop it needs, as Seastar's shard-aware clients do, so a chunk write touches no core but its two ends'; one connection per node pair would cost two cross-core wakeups per operation. A request that reaches the wrong loop after a shard moved is to be forwarded through the inbox, its reply naming the new owner, so the owner map is only a hint; no dispatch forwards yet ([TCP network driver](../checklist/phase-5.md#phase-5-default-drivers)).
- **One spare P, and no more Ps than the CPU limit.** With as many busy loops as Ps, `sysmon` retakes a blocked loop's P (2.9 µs per write) and the collector and workers wait for one; Ps beyond a CPU limit run more threads than the CFS quota pays for, and the kernel stalls them all until the next period ([GOMAXPROCS quota spike](spikes.md#appendix-gomaxprocs-under-a-cpu-quota-spike)). So the daemon sizes from Go's own default `GOMAXPROCS`, which follows the cgroup limit (`loop.Size`): under a limit it runs one loop fewer than that default and leaves `GOMAXPROCS` to the runtime; without one, a loop per CPU and one P more. A limit equal to the CPU count reads as none, an accepted P too many. The chart asks for an integer limit of at least 3 CPUs or none. A limit lowered while the daemon runs leaves no spare P, which it reports until it restarts.
- **Raw syscalls where nothing blocks.** Reads, writes and sends on non-blocking descriptors use `unix.RawSyscall`, and `epoll_wait` and anything else that can block `unix.Syscall`: 1.4 µs less per write.
- **Never wait inside `io_uring_enter`.** The ring signals completions on its eventfd. Waiting in `io_uring_enter` instead would need a bound for the loop's timers and a way for its inbox and sockets to end the wait, and on the durable write benchmark (`TestDurableWriteBenchmark`) it gave no consistent latency gain, saving CPU only after idle gaps under the `powersave` governor. At queue depth 1 the governor matters more than the wait, so a node whose low-load latency matters runs `performance`; the daemon leaves the governor as it finds it.
- **Loops are not locked to OS threads** (35 against 29 µs per write), except where a C library requires its own thread, as SPDK's `spdk_thread` does.
- **A loop waits only on its epoll set.** A goroutine blocked in `epoll_wait` cannot also wait on a channel, so everything that can wake a loop is a descriptor: its sockets, its io_uring eventfd, one timerfd armed for the earliest deadline in the loop's timer heap, and one eventfd for its inbox. Others hand it work through a lock-free multi-producer queue and write the eventfd only when no wake is pending, so a burst costs one wakeup. No channel, `select`, `time.Timer` or `time.AfterFunc` on the data path.
- **Bounded passes** and **one `writev` per descriptor per pass**, gathering every frame ready for it: syscalls set the cost of a write, and batching halved Rust's and cut Go's by 29%. Watching is level-triggered, so a connection left unread past its budget is reported again next pass. At the queue cap (`Config.QueueCap`, 16 MiB, provisional) the loop drops its clients' read interest and reads only peers until the queue falls below it, so it sleeps rather than spins on clients it will not read.
- **Traces, not logs.** A loop records every event, action and syscall as a fixed-field trace record and never writes a free-form log line ([Testing the design decisions](testing-clusters.md#testing-the-design-decisions)). An inbox post's eventfd write is the poster's, on any goroutine, so the inbox counts it (`Inbox.Wakes`) instead.

### A pass and the kernel seam

Everything a loop asks of the kernel that involves time or waiting goes through one interface, `loop.Kernel` (register descriptors, wait, wake, read every clock together, arm the timerfd), so its tests run many loops stepped on scripted clocks (`internal/loop/looptest`) from the simulator's scheduler ([Testing strategy](testing.md#testing-strategy)); the real one is `loop.Epoll`. A connection's ID carries a count of its slot's earlier holders, so an ID kept past its connection names nothing.

**A pass** (`Loop.Pass`):

1. Wait in `epoll_wait`, blocking only when `Loop.Pending` reports no work left (I/O merely in flight does not count: its completion wakes the loop).
2. Read every clock together, and deliver `Resumed` if the node stood still.
3. Fire the timers due when the pass began, so the pass stays bounded.
4. Deliver disk completions, then the inbox's posts.
5. Handle peer messages, then client reads, each within its budget.
6. Write each descriptor's frames with one `writev`, make one `io_uring_enter`, and arm the timerfd if the earliest deadline changed.

So every event is handled at a time no earlier than when it became ready, as in FoundationDB's loop (`flow/Net2.cpp`). Reading the clocks before the wait would be unsafe for [leases](epochs.md#epoch-changes-and-failure-detection): a pass could serve on the old lease the reads that woke it after a suspend, handle an expiry timer and a read ready together at a `Now` from before the expiry, and record a grant's arrival early, making the grantor-rate bound too low. Peers come before clients so that a holder that lost time ends its leases before it serves a read that waited behind the grantor's messages.

The seam's other rules:

- **Timers fire from the heap, not from the timerfd's readiness**, and `Arm` is called only when the earliest deadline changed. The timer heap is a pure function in `internal/core` and fires equal deadlines in `TimerID` order.
- **One `Resumed` detector for the loop and the simulator.** `core.Resumed` reports a suspend when `CLOCK_BOOTTIME − CLOCK_MONOTONIC` grew by at least `core.ResumeThreshold` (1 s), a changed VMClock marker, or a `CLOCK_BOOTTIME` or `CLOCK_MONOTONIC_RAW` reading below the last. Both take their first reading when the loop or machine is made, so a stop before the first pass is seen.
- **`Now` and `Raw` never go back.** A reading below the last leaves them at the last value and delivers `Resumed`, so a holder ends its leases at once rather than late by the step. Whether Linux ever returns such a reading is an [open question](roadmap.md#roadmap-and-open-questions).
- **Trace records take their tick from the pass's clock reading**, never a clock read of their own.
- **The clock read is bracketed** between two `CLOCK_MONOTONIC` reads and retried while they lie more than ε = 1 ms apart, so a stall between the reads, from descheduling or CFS throttling, does not look like a suspend and end every lease. The vDSO read is the runtime's `nanotime`, linked by name, since `x/sys/unix` makes every `clock_gettime` a syscall ([tech debt](../tech-debts.md)). ε and the threshold are provisional ([open question](roadmap.md#roadmap-and-open-questions)). The read costs 365 ns a pass ([driver testing study](../../studies/driver-testing/README.md)).
- **The VMClock device is used wherever it exists**, since only its marker shows snapshot restores and live migrations ([VM pause spike](spikes.md#appendix-vm-pause-spike)). `NewEpoll` maps `/dev/vmclock0` read-only; with no device the marker reads 0 and `Epoll.VMClock` says so, and a device that cannot be mapped, or is not a VMClock, fails `NewEpoll` rather than leave the node blind. The device is root's, mode 0600, so the daemon runs as root or a udev rule grants it read access. A sequence count the host leaves odd reads as a changed marker, one `Resumed`, rather than a hang.
- **Nothing else in `internal/loop` or `internal/driver/…` reads a clock.** `tools/sansio`'s rule set for those packages refuses clock and timer calls outside `epoll_linux.go`, channel operations, `select` and `range` over a map.

### Disk I/O: io_uring

`internal/driver/uring`: a ring per loop that the driver maps and drives with raw syscalls, since Go's standard library has none; `Loop.AttachDisk` puts its eventfd in the loop's set. The ring is set up with no flags: `IORING_SETUP_SINGLE_ISSUER`, which `DEFER_TASKRUN` needs, fails submissions from any thread but the first, and a loop goroutine is not locked to one.

- **Fixed buffers.** The loop's pool is fixed in size, so the driver registers its regions once (`IORING_REGISTER_BUFFERS`) and its disks as fixed files, and a one-buffer read or write uses `READ_FIXED`/`WRITE_FIXED`, saving 5 to 8% of the CPU per I/O in page pinning ([io_uring registered buffers spike](spikes.md#appendix-io_uring-registered-buffers-spike)). A gathered write stays a plain `WRITEV`, since `WRITEV_FIXED` needs Linux 6.15 and its pin is small beside a flush. Without `IPC_LOCK` registration fails with `ENOMEM`, and the driver issues plain `READ`/`WRITE`, reported in its `Status`.
- **A write and its flush in one submission.** A round's write and its `IORING_FSYNC_DATASYNC` go linked (`IOSQE_IO_LINK`), so the flush starts only after the write and is cancelled if it fails. Contract: a flush never runs before its write has completed, even when the kernel cuts a chain for want of a request (`io_submit_sqes`, Linux 6.12): the driver takes back what the kernel did not take and the rest waits for the taken part. A short transfer or any error result completes with `DiskIO`, and so, at once, does a linked flush that does not follow a write of its own disk queued in the same pass, since run unlinked it would report durable a write it never waited for. Under `durability: fua` a write carries `RWF_DSYNC` and a flush submits nothing; `flush` stays the default since FUA cost 2.2 ms per 4K write on the measured drive ([On-disk format](on-disk-format.md#on-disk-format)).
- **A trim zeroes the segment header.** On a raw device a `DiskTrim` is a `BLOCK_URING_CMD_DISCARD` (Linux 6.12) with a 4 KiB write of zeros over the segment's header hard-linked behind it (`IOSQE_IO_HARDLINK`); on a file it is the write of zeros alone, so the file stays written in full. A freed segment's header then reads as zeros whether the discard ran, failed or leaves old data readable, which a driver cannot learn reliably, and recovery never reads a freed segment in full ([On-disk format](on-disk-format.md#on-disk-format)).
- **Raw devices** are opened `O_DIRECT` and `O_EXCL`, so a second daemon or a file system cannot open one beside the first. A ring's file table holds that claim until the kernel tears the ring down, so `Close` unregisters it first (only with nothing in flight before Linux 6.13, where unregistering waits, [`io_rsrc_ref_quiesce`](https://git.kernel.org/torvalds/c/7029acd8a950)), and the daemon retries a busy device every 10 ms for up to 2 s, the teardown of a killed process's ring, before failing the disk.
- **A failed ring is a failed disk.** `io_uring_enter` is retried on `EINTR`, `EAGAIN` and `EBUSY`; any other error marks `Status.Failed` and completes every operation, queued, in flight or later, with `DiskIO`, so the log sees a failed disk rather than the daemon panicking. The kernel may still touch buffers it was handed, so the driver quarantines them (`Pool.Quarantine`): never handed out again while the pool lives, a bounded leak on a dead disk. `Close` quarantines the same way.
- **Containers.** Docker's default seccomp profile refuses `io_uring_setup` with `EPERM`, so the daemon runs under a profile that allows the `io_uring_*` calls.

### The FUSE device

`internal/frontend/fuse` reads and writes a mount's device one request at a time: each read of `/dev/fuse` returns one request and each write must be exactly one reply, so the frontend owns the descriptor on the loop and writes each reply with its own `write`, outside the loop's `writev`. A `READ`'s reply is built in place, each chunk's data copied once into a pool buffer behind header room, rather than gathered from the chunk client's buffers, which would hold every part until the last arrives. The mount runs on loop 0, which hosts no MetaStore replica, so its `meta.Client` never sends to its own loop.

### Network: the TCP driver

`internal/driver/tcp`, on raw non-blocking sockets; the daemon passes in how to dial a peer loop and the listening socket, so tests can hand it socketpairs.

- **One connection per peer loop**, opened by its first send or accepted; each side's first frame is a hello naming its loop and incarnation, and a message before it ends the connection. Two loops that dial each other at once keep the dial from the lower address. A peer known only from an accepted connection is forgotten once it ends, so the operator's one-shot command processes leave nothing behind.
- **User timeout and keepalives.** Every socket sets `TCP_NODELAY`, since the loop already gathers a pass's frames, and keepalives (after 2 s idle, every 1 s) under a `TCP_USER_TIMEOUT` of 10 s (`core.PeerTimeout`), so a connection whose data, keepalive or window probe goes unacknowledged that long ends in one `PeerLost`. Without them a silent drop or a dead machine leaves a connection half-open for Linux's 15 minutes of retransmits, or its 2 hours of idle before a first keepalive, and a peer that stopped reading holds its sender's connection until the sender has queued 32 MiB. The core keeps its own deadlines and never relies on the timeout, which only frees a dead connection, and records its `PeerLost`, sooner. The kernel times it on a clock a time daemon may run 22.6% fast, so it is the control plane's failover budget (`ops.Failover`, 7.5 s) on such a clock, rounded up: by then the core has acted on its own clocks, and a shorter one would turn congestion or a briefly stalled reader into reconnects while the core still counts on the connection. The simulator ends a connection the same way when a pause that keeps messages outlasts it.
- **Framing.** A 12-byte header with a CRC32C over the whole frame, then inline bytes and data, at most 16 MiB (the layout is the package's). A bad frame ends the connection as one `PeerLost`; a frame cut off by a reset is never delivered.
- **Reads** are one `readv`: the current frame's data straight into its own block-aligned pool buffer, plus a read-ahead for the frames behind it, 64 KiB after a small frame and 4 KiB after a large one, so a burst of small frames costs one syscall and a large frame copies at most 4 KiB.
- **Sends.** A connection holds at most 32 MiB and one frame, above the loop's queue cap, so a peer that keeps reading never reaches it; one that stops reading ends the connection with a `PeerLost` rather than muting the sender, since Raft and replication cannot stall for one slow peer, and the core resends what a lost connection took ([Sends, reconnects and held writes](chunkstore.md#data-layer-chunkstore)).
- **Reconnects.** A failed dial backs off from 10 ms to 1 s, half of it jitter from the loop's seeded source, and a send meanwhile gets its `PeerLost` by the next pass, since nothing above the driver has a timeout of its own. An accept error that lasts (`EMFILE` and its kin) pauses the listener for the same backoff.

**A short pool holds a link back.** Frames are gathered into batch buffers the size of what the connection already has queued, from 64 KiB to 512 KiB, or of the frame alone when the pool has no more. When the pool has no buffer for a frame read or sent, the driver holds the connection: it stops reading it, keeps its queue, what it read but has not decoded and the frames sent since, and asks the pool again every 10 ms for one buffer as large as its longest free run; the peer sees a full window, as from a slow reader. A held send's data stays in the pool buffer it was sent from, which the driver keeps (`Keep`, in the [driver contract](#driver-contract)) until the frame is queued or its connection closes, since the core may free it first: the chunk client frees a resent write's buffer on the first answer, from either primary, and a fenced client's `Abandon` frees every write's at once. Only frame headers, inline bytes and what was read go on the Go heap, at most 4 MiB a driver.

- **A hold ends in 8 s.** A connection held for 8 s, or past the heap bound, closes for `no_buffer`, so a link that cannot move bytes ends before one whose peer stopped answering, and a leak still shows as closed links: since Linux 5.11 the peer's kernel ends its side once our window has stayed shut for its `TCP_USER_TIMEOUT` (10 s), as a timeout it counts as a break, so the hold ends first. A held connection is not read, so a peer's clean close (a FIN alone) is seen only when the hold ends, as `no_buffer` up to 8 s late, while its frames before the FIN are kept; a reset or a timeout is seen at once, with its errno.
- **A close for want of a buffer is no break of the link**, nor one for a message over the data limit or a full send queue. A frame closed for `no_buffer` is sent again by the machine that keeps it, for as long as it waits for its answer: nothing gives up on it, since a give-up would fail a write-back flush the application was told had succeeded, an automatic loss ([Automation](automation.md#automation-and-overrides)).
- **A leaking pool is made loud rather than bounded.** It needs its node restarted: a storage node's restart loses nothing, and a mount node's fails its buffered write-back as a give-up would, but by the operator's hand. Status raises the loop once its links close this way again and again for a frame its largest free run still cannot take ([Node facts](operating.md#node-facts)). A mount's pool, sized for twice its write-back budget, was not seen to pin itself in a simulation of its flushes; two storage loops whose pools fill with writes to each other is an [open question](roadmap.md#roadmap-and-open-questions).
- **Rejected:** copying held data to the heap, which bounded what could wait to one chunk write's frame, so a mount flushing two chunks to one primary, or any frame behind a held chunk write, closed the link; asking the kernel for the half-close while held, which would report it on every pass, level-triggered, until the hold ends, and cost the frames before it; closing at once, which turned a pool short for a moment into lost replies and a break every second (issue #22); a buffer reserved per connection, which would cost the pool for every idle link and still fail a larger frame; the client giving up a frame after a number of closes, since the close reaches it as a lost connection, no different from its peer's restart, and telling them apart takes a new message from driver to machine and a client step the epoch model does not have (a write completed with no answer, whose trim the watermark must still cover); the receiver answering a refusal, since it has not read the request past its head, and handing a machine the head without its data either breaks the rule that a connection delivers every frame or none after a gap, or needs every machine to handle the half-frame.

### Memory

- **Long-lived bulk structures hold no pointers.** The memtable is a copy-on-write B+-tree of 4 KiB pages that refer to each other by `uint32` number, and the chunk index and similar tables are slices of integers, so collection costs under 3 ms of CPU at 20 million entries instead of 1.25 CPU-seconds per cycle ([Go memtable spike](spikes.md#appendix-go-memtable-spike)).
- **Bulk memory lives outside the Go heap**, in slabs mapped with `unix.Mmap` and held as `[]byte`: memtable pages, index tables, retained Raft entries and I/O buffers. Three reasons: the heap goal is `GOGC` percent above the live heap, pointer-free memory included, so 16 GiB of memtable on the heap would let the heap grow toward 32 GiB; `O_DIRECT` and io_uring need page-aligned buffers; and a slab registers once with io_uring, SPDK or RDMA (SPDK's memory is allocated by its C library; RDMA registers the pool's own regions as the pool maps them). A slab hands out only `[]byte` and sans-IO code may not import `unsafe`, so off-heap memory, which the collector does not scan, never holds a Go pointer. Its regions, at most 1 GiB, never move, so a registration stays valid as it grows.
- **Managed by hand, checked by generation.** A buffer used after it is freed would read another buffer's data rather than crash, so a pool handle carries a generation, and a freed or stale handle panics in every build. The pool is `core.Pool`, the same first-fit allocator over the slab as over the simulator's Go slice, so both pass one set of pool tests. Memtable pages carry no generation, since they never leave their tree.
- **Every tree's pages come from its loop's slab and go back to it.** An LSM tree carves its memtable's pages from `Config.Pages`, the page slab of its loop, which reuses returned pieces and so grows to the loop's peak, and whoever drops a tree closes it (`Tree.Close`). Sorted runs and retained Raft entries are still on the Go heap ([tech debt](../tech-debts.md)).
- **I/O buffers are handles**, never `sync.Pool`, which empties at collections, has no bound and cannot be registered for DMA; `sync.Pool` is for scratch off the data path. Each loop has its own slab and a handle does not say whose it is, so another loop may read a buffer it is handed but only its own loop frees it; a record handed to a disk's owner is copied into the owner's pool ([On-disk format](on-disk-format.md#on-disk-format)).
- **A store's loop keeps a recovery reserve.** Its pool holds, beyond its 64 MiB, a reserve that only `AllocReserved` reaches, and the store lets one recovery read at a time take it: the read's image and the fetches that fill it, four in flight at most, go there, other recovery reads take only ordinary room and retry at the next second, and the primary leaves the blocks the interval's writes cover out of the image in place (`Pool.Shrink`) rather than in a copy. A client write held for a chunk's recovery keeps its buffers until the recovery ends, and the writes that wait on it keep theirs (a mount's flushes, the chunk client's copies): with no reserve they filled the pool the recovery read needed, and the write waited for ever (issue #194). `chunkstore.RecoveryReserve` derives the size from what that read holds at once at most, about 24 MiB at the defaults: an image as large as a message carries (`core.MaxMsgData`, 16 MiB), since its head holds a resend record per session watermark and older-interval entry, which nothing else bounds, and a larger one is refused as no message could carry it; a chunk's blocks of fetched data; four record headers, each a block and a reread as long as a record; and a block per empty chunk the replica recovers at once. Fetching four at a time, rather than every extent at once, keeps the headers bounded: a chunk of one-block extents from records with long headers would otherwise take a header per block, each up to a record long. Rejected: bounding each holder below the pool, as the writes held come from every client of the PGs the loop leads, however many; recovery reads in pieces, a protocol change that still needs room nobody else can take; and a reserve the store allocates itself, since the image leaves the store in a send and the driver frees it. A recovery write the loop receives, at a target or at a primary that lacks the chunk, still takes ordinary room ([open question](roadmap.md#roadmap-and-open-questions)).
- **No Go arenas.** `GOEXPERIMENT=arenas` is on hold upstream, and pages already cost 0.0% of CPU in collection against 9.3% for a memtable in an arena.
- **`GOMEMLIMIT` budgets the Go heap**: both daemons take a budget as `-memory` (MiB) and set `GOMEMLIMIT` to it less the slabs mapped, lowered as slabs grow but never below a 64 MiB heap, since a limit near 0 keeps the collector running back to back while the soft-limited heap grows anyway. A start whose budget does not cover its pools, its slabs' first regions, its loops' [trace rings](operator-tools.md#flight-recorder-and-support-bundle) and that minimum is refused; without `-memory` the limit is left alone. The budget does not bound slab growth: memtable flushing bounds each tree's pages, and those caps do not yet come from the budget ([tech debt](../tech-debts.md)).
- **Hot paths allocate nothing**, held by `testing.AllocsPerRun` tests that fail `go test` and by benchmarks that report allocations (`b.ReportAllocs`).

### Concurrency outside the loops

- **Read-mostly tables** (the placement table, the session table) are immutable values published through `atomic.Pointer`: a reader loads the current one without a lock, an update publishes a new one, and the collector frees the old.
- **Latency paths use typed atomics and fixed slot tables** instead of a mutex, a map and a channel: queue-depth-1 p50 67 against 84 µs. Counters written by different cores are padded to a cache line.
- **CPU-heavy background work runs on worker goroutines** (cleaner copies, erasure coding, compaction) that send results to the owning loop's inbox as events, so each index keeps one writer. A device's loop starts a goroutine for each merge step and cleaner job its store hands out (`node.Device.Due`), which mails the finished job back through the inbox for the loop to install (`Device.Install`). The store already bounds how many are out, a step per merge worker and a job per cleaner pass, so these goroutines are the disk's workers; long-lived workers fed by a queue would add the queue and its shutdown for the same bound. A worker that never mails its job back, or a loop that never hands jobs out, shows only as time: a step or job takes well under a second, so the disk's facts give the age of its oldest job out and how long its index has held more runs than it keeps with no step of its own merges installed, and past `ops.StuckWork` (a minute) either raises `disk_work_stuck`. The runs it keeps are its run limit or the three below which it merges nothing, whichever is more: the limit is 1 on a small index, so against the limit alone two runs would read as stuck. A count at one read, of runs or of cleaner passes waiting, cannot tell a busy worker from a stopped one, and a running merge's inputs count until its last step, so a long merge holds the index over while it works: the clock restarts at each step of the index's own merges, and a step of a Raft shard's tree on the same disk leaves it running. The node waits for jobs out before it unmaps the pools their buffers live in. In stepped tests the jobs run inline as steps of the scheduler or the harness. The cleaner's copy work costs Go 1.12 to 1.24× Rust.

### Libraries and build

- **CRC32C from `hash/crc32`** (Castagnoli table), which uses SSE4.2 on amd64 and the CRC32 instructions on arm64.
- **Encodings are hand-written** over `encoding/binary`'s `Append*` and `PutUint*` into caller-provided buffers, with no reflection (`encoding/gob`, `encoding/json`, `binary.Read`/`Write`) on the data path. Every decoder has a native fuzz test.
- **cgo only in the SPDK driver**, behind a build tag so the default build is pure Go, and every crossing carries a batch. The RDMA driver loads `libibverbs` with `purego` and makes the data-path calls (post send and receive, poll and arm a CQ, take and acknowledge a completion event) through an assembly trampoline per architecture into `runtime.cgocall`, 18 ns and no allocation per call, as cgo costs; `purego`'s own call allocates each time ([RDMA spike](spikes.md#appendix-rdma-spike)). The cost is that purego's stand-in cgo runtime is linked into every build, so the daemon runs in cgo mode on every node and a Go upgrade waits on purego ([tech debt](../tech-debts.md#workaround-c-calls-through-purego-and-a-runtimecgocall-trampoline)). `unsafe` only in `internal/loop`, for the raw `read` and `writev` syscalls, and in driver packages, for rings, cgo, C calls and registered memory.
- **Release builds use PGO** (a committed `default.pgo`) and ship for `amd64` at the default `GOAMD64=v1` and for `arm64`. `GOAMD64=v3` gained under 3.5% and would exclude homelab CPUs without AVX2, such as Goldmont Plus Celerons.
- **The toolchain is pinned** in `go.mod`, and `scripts/lint.sh` runs `gofmt`, `go vet` with the sans-IO analyzer, `staticcheck`, `govulncheck` and a dependency license check.

### Runtime failure classes

| Failure | Handled by | Checked by |
| --- | --- | --- |
| The node or VM stood still (suspend, pause, snapshot restore, live migration) | `Resumed`: a holder ends its leases | `models/sessions`: `NoFenceWhileLeased` (`neg-ignore-resumed`); lease clocks: `models/epoch`'s `OneReader` (`neg-grantor-faster-clock`) |
| A clock reading goes back | `Now` and `Raw` hold their last value; `Resumed` | (no spec checks this yet; `TestSteppedClocksThatGoBackHoldAndDeliverResumed`, `TestResumedSeesASuspendAMarkerChangeOrAStepBack`) |
| A stall between the clock reads (descheduling, CFS throttling) | Bracketed read, retried past ε | (no spec checks this yet; `TestNoResumedUnderThrottling`, `TestAStopInsideTheClockReadIsBracketedOut`) |
| A Ps-above-limit CPU quota | Loops sized from Go's cgroup-aware default, one spare P | (no spec checks this yet; `TestSizeFollowsTheCPULimit`) |
| A silent drop, a dead machine, a peer that stopped reading | `TCP_USER_TIMEOUT` and keepalives end the connection in one `PeerLost`; the core acts on its own deadlines first | `nettest` |
| The pool has no buffer for a frame | The link is held, then closed for `no_buffer` after 8 s; the frame is resent; repeated closes raise the loop | (no spec checks this yet; `TestAFullSendersPoolHoldsTheLinkAndLosesNothing`, `TestAFullReceiversPoolHoldsTheLinkAndLosesNothing`) |
| The ring fails | The disk fails; every operation completes `DiskIO`; buffers quarantined | `internal/driver/uring`'s tests |
| A raw device still held by a killed process's ring | Retried every 10 ms for up to 2 s | (no spec checks this yet) |
| The kernel cuts a linked write-and-flush chain | The flush waits for its write or completes `DiskIO` | `internal/driver/uring`'s tests |

## Package layout

One Go module, `github.com/nvcnvn/rock-solid`, with everything but the binary and tools under `internal/`:

| Package | Contents | Sans-IO |
| --- | --- | --- |
| `internal/core` | `Event`, `Action`, `Context`, `IOBuf`, the buffer pool contract and the block pool both drivers' pools run on, IDs and the PG hash, CRC32C, seeded RNG, outstanding peer requests, the `Resumed` detector and the timer heap | Yes |
| `internal/disklog` | Segments, record codec, group commit, recovery, segment usage table, which segments the cleaner may free, TRIM pacing | Yes |
| `internal/lsm` | Page-tree memtable, sorted runs with Bloom filters, compaction, point-in-time views and restore; later a block cache | Yes |
| `internal/lease` | Loop-pair lease grants with support epochs, expiry with the drift margin, the restart wait; used by primary read leases and Raft leader leases | Yes |
| `internal/chunkstore` | Chunk index, the cleaner, replica primary, pools, placement, peering, primary read leases, failure detection | Yes |
| `internal/raftshard` | etcd-raft `RawNode` wrapped in `OnEvent`, its `raft.Storage` over the disk log | Yes |
| `internal/meta` | MetaStore shard state machine, key encoding, cross-shard transactions, sessions, inode owner, the control-plane leader's machine and its host, and a replica's `loop.Shard` on the round driver | Yes |
| `internal/node` | A storage node's machine beside its replicas (device starts, heartbeat to the control-plane leader, placement tables and disk membership for its replicas, its side of session fencing), each device's machine, and the process's wiring on its first loop (`Process`: adopting or mounting anew, the order of a pass between the node and its mount, holding and releasing the mount's descriptors), whose system calls stay in `cmd/rock-solid` | Yes |
| `internal/fuseproto` | FUSE protocol codec: request decoding, reply and notification encoding, saved `INIT` parameters | Yes |
| `internal/fsclient` | The FUSE daemon's sans-IO half per mount: requests turned into MetaStore `Txn`s and chunk I/O, handles, the write-back buffer under its space grant, and the `Mount` that answers `INIT` and frames the replies the frontend writes | Yes |
| `internal/sim` | Deterministic scheduler, simulated disk, network and clients, invariant checker, history recorder; `sim/clock`, the per-node clock model, which imports nothing else of the simulator so `looptest` can use it; `sim/toy`, a toy protocol with bugs to plant; `sim/lincheck`, the Porcupine check, kept apart since Porcupine runs goroutines | Yes |
| `internal/loop` | Event loop runtime: off-heap slabs and the buffer pool on them, the kernel seam over epoll, clocks and timerfd, inbox, the disk ring a driver attaches, round driver | No |
| `internal/loop/looptest` | Stepped kernel on scripted clocks, the loops as actors for `internal/sim`'s scheduler, and `Wire`, the framing the loop's own tests use | No |
| `internal/loop/nettest` | The shared network suite every network driver passes | No |
| `internal/driver/uring`, `…/tcp`, `…/spdk`, `…/rdma` | One package per backend; SPDK uses cgo behind a build tag, RDMA loads `libibverbs` at run time | No |
| `internal/frontend/fuse`, `…/ublk`, `…/s3` | Protocol adapters onto the core | No |
| `internal/csi` | Kubernetes CSI driver | No |
| `internal/testenv` | A test's skip for want of what the machine should provide, a failure under CI | No |
| `cmd/rock-solid` | The single binary that wires the drivers and frontends picked by flags | No |
| `tools/sansio` | The `go vet` analyzer for sans-IO packages, with a narrower rule set for the loop and driver packages | No |
| `tools/maelstrom` | The Raft shard as a Maelstrom node, for the `lin-kv` workload | No |
| `models` | TLA+ specifications | |
