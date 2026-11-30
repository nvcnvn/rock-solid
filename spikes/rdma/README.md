# RDMA spike: Soft-RoCE between two VMs, Go to libibverbs, a driver on the shared network suite

**Question.** What must the phase 9 RDMA network driver look like to keep the [driver contract](../../docs/design/modularity.md#modularity-sans-io-core-pluggable-drivers) and "Runtime in Go" (event mode, no allocation per operation, registered pool buffers), and to run as one binary on nodes with and without rdma-core? Five parts: (1) can two VMs on the Mac run Soft-RoCE between them; (2) how does Go reach `libibverbs` without a C compiler on the box, and what does a call cost; (3) does event mode on the completion channel fit the loop, with zero allocations and registered pool regions; (4) can a minimal driver pass `internal/loop/nettest`, and what in the suite assumes TCP; (5) how does a pair negotiate RDMA after TCP.

**Setup.** Two Lima 2.3 `vz` VMs, Ubuntu 24.04 arm64 (kernel 6.8.0-147, rdma-core 50.0, perftest 24.01, Go 1.27.4), 2 vCPU and 4 GiB each, on an M4 Pro Mac mini. `rdma_rxe` sits on each VM's `eth0` on Lima's `user-v2` network: **`vzNAT` does not route between VMs** (ping 100% loss), and `lima:shared` needs `socket_vmnet` installed as root on the Mac. The repository is mounted read-only in both VMs. Stand-ins: Soft-RoCE for a NIC, so no performance conclusion carries to real hardware (see the [bypass-drivers spike](../bypass-drivers/)); a user-mode virtual network under it, slower again. The Go code is its own module (`go/`), which imports the main module's `internal/` packages through a `replace`.

```
./vms.sh create                                   # once
~/.claude/bin/res run --cpu 1 --mem 8 --name "rdma: VMs" -- ./vms.sh hold &   # VMs up while it runs
~/.claude/bin/res run --cpu 4 --mem 1 -- ./vms.sh setup   # packages, rdma_rxe on eth0, Go (again after each boot)
~/.claude/bin/res run --cpu 4 --mem 1 -- ./perftest.sh > results-perftest.txt
~/.claude/bin/res run --cpu 4 --mem 1 -- ./vbench.sh   > results-vbench.txt
~/.claude/bin/res run --cpu 4 --mem 1 -- ./suite.sh    > results-suite.txt
limactl shell rs-rdma1 bash -c 'gcc layout.c -o /tmp/l && /tmp/l' > go/verbs/layout.go && gofmt -w go/verbs/layout.go
./vms.sh stop
```

Raw output: [results-perftest.txt](results-perftest.txt), [results-vbench.txt](results-vbench.txt), [results-suite.txt](results-suite.txt).

## Results

| Test | Result |
| --- | --- |
| Q1: devices | `rxe0` in both VMs, RoCE v2, active MTU 1024 on a 1500-byte link, the IPv4-mapped GID at index 1 |
| Q1: `ib_send_lat` rdma1 → rdma2 | One-way typical: 64 B 42 µs, 4 KiB 35 µs, 64 KiB 217 µs, 1 MiB 2.6 ms; tails to several ms at 64 KiB and up |
| Q1: `ib_send_bw` | 270 MB/s at 1 KiB, a plateau of about 400 MB/s from 64 KiB |
| Q2: how to load `libibverbs` | `purego.Dlopen` with `CGO_ENABLED=0` works, and so does the same binary with cgo on. Either way the binary is **dynamically linked** (`ld-linux`, libc, libdl, libpthread): a static Go binary cannot `dlopen` |
| Q2: the data path's functions | `ibv_post_send`, `ibv_post_recv`, `ibv_poll_cq` and `ibv_req_notify_cq` are static inlines in `verbs.h` that call the provider through `ibv_context.ops`; Go calls those pointers. Struct offsets come from [layout.c](layout.c), run once against the headers |
| Q2: one `poll_cq` on an empty CQ | `purego.SyscallN`: 67 to 80 ns and **one allocation per call**. A 20-line assembly trampoline through `runtime.cgocall` with an argument block in off-heap memory ([call.go](go/verbs/call.go)): **18.2 ns, 0 allocations**. cgo: 19.4 ns, 0 allocations |
| Q2: no library / no device | `dlopen` fails → "transport = TCP"; library but `rxe0` deleted → "no RDMA device" → TCP |
| Q3: 64 B SEND ping-pong, two QPs on one device | Busy poll and event mode both 2.1 µs p50, 0 allocations in 20,000 round trips (every call through the trampoline). Event mode never slept: rxe completes a loopback send before `ibv_post_send` returns, so the poll after re-arming always finds it |
| Q3: registration | 4 MiB `ibv_reg_mr` 0.3 ms. Ubuntu's default memlock limit in the VM is 488 MiB (1/8 of RAM); with `ulimit -l 1024` and no `CAP_IPC_LOCK` the 4 MiB registration fails. purego reports errno 0 for it: `errno` needs reading through libc |
| Q4: `nettest` on the spike's driver ([rdmanet](go/rdmanet/driver.go)) | **All 8 cases pass**, 20 runs in a row; the two simulator-only cases are skipped as for TCP. The reader that stops gets 5 of 41 messages and its sender one PeerLost, exactly as on loopback TCP |
| Q4: what the suite assumes | Nothing in the `Net` interface or the cases is TCP's. Two things surfaced: "every live pool holds nothing at rest" means standing receive buffers cannot come from the core's pool; and a send to a peer whose PeerLost is pending must not open a new pair (the suite's held-buffer check, and the contract, count every buffer sent before that PeerLost) |
| Q4: the loop | The loop has no slot for a driver's readiness fd: one `Disk` ring, and its `TokenDisk` handler `read`s the fd itself, which would steal events `ibv_get_cq_event` must read (libibverbs counts them for `ibv_ack_cq_events`, and passes each to the provider's `cq_event`). The spike put a `dup` of the channel fd in the loop as a connection the driver owns, so the loop calls `Read` and the driver drains it |

## How the spike's driver works

Every peer loop gets a TCP connection as the TCP driver opens it, with the same dial-at-once rule, backoff and PeerLost; its hello carries the QP number, PSN and GID. The accepting side connects its RC QP (INIT, RTR, RTS with `retry_cnt` and `rnr_retry` 6), posts 32 receive slots of 64 KiB and answers; the dialer connects on the answer and sends an empty SEND, and only then may the accepting side send, so nothing reaches a QP still in INIT. The TCP connection then carries nothing; its end, or any failed completion, ends the pair with one PeerLost.

Messages are a byte stream of frames (data length, inline length, inline, data) cut into SENDs of at most 64 KiB. A frame's header and inline bytes go into a 1 MiB registered ring per pair, consecutive ones coalesced into one SEND; its data is sent straight from the pool buffer, whose regions the driver registers as the pool maps them. The receiver copies data out of its slot into a fresh pool buffer. Credits: each SEND's immediate returns the slots its sender reposted; a pair keeps one credit back for an empty SEND that returns credits alone once half are owed, so `rnr_retry` never has to be 7. One CQ and completion channel per loop; all sends signaled; one `ibv_post_send` chain and one `ibv_post_recv` chain per pair per pass, in `Flush`. A Reply buffer is reference-counted across the pairs it was sent on and freed after its last SEND completes; dropping a reference waits until the output being executed has run, as the TCP driver's frees do.

## Conclusions

1. **Go reaches libibverbs without cgo**: `purego` for `dlopen`/`dlsym` and the setup calls, and an own assembly trampoline for the four data-path calls, at cgo's cost (18 ns) and with no allocation; `purego.SyscallN` allocates on every call, so it may not sit on the data path. Builds need no C compiler, so the box and the Mac cross-compile it. The trampoline is per architecture (arm64 here; amd64 is the same 20 lines), and the struct offsets are generated once from rdma-core's headers; the verbs ABI behind them is versioned (`IBVERBS_1.1`) and stable.
2. **A binary that may `dlopen` cannot be static.** This holds for cgo and purego alike, so "one binary with and without rdma-core" means a dynamically linked daemon, needing glibc's loader in its image. That reverses "one static binary" in design.md for the release build.
3. **Event mode fits the loop once a driver can add its own readiness fd that the loop never reads.** The loop needs a general hook (a list of rings: fd, reap, submit, waiting, each draining its own fd) instead of one `Disk`. The CQ is re-armed after a poll finds it empty and polled once more, so a completion that came before the arm is not missed.
4. **The driver contract holds unchanged**: pool buffers sent zero-copy, Reply buffers freed after their last SEND completes, every buffer released before the peer's PeerLost, one PeerLost per pair. Receive slots are the driver's own registered memory, and each message's data is copied once into a pool buffer; receiving straight into pool buffers would need RDMA READ or WRITE with a credit for each buffer, an optimisation for the real driver to measure on a real NIC.
5. **Negotiation is a hello block.** The pair's transport is fixed when its TCP connection is named: both hellos carry an RDMA block (QPN, PSN, GID) when the node has a usable device and registered its pool, and the pair is RDMA only if both do; otherwise it is the TCP driver's connection as today. A dialer with a device waits for the answer before sending, one round trip at connect; one without sends at once. A mixed cluster then negotiates per pair with no extra state. Not run here: the spike's driver always uses RDMA, and its suite runs all nodes on one VM's device.
6. **Soft-RoCE on two Mac VMs is a functional lab only**: 35 to 42 µs one way for small messages and 400 MB/s, with millisecond tails, through a user-mode network.

## Proposed `internal/driver/rdma`

Ready to build; the pieces, in order, each a reviewable change:

1. **Loop: more than one readiness fd.** Replace `AttachDisk`'s single ring with a list of rings (fd, reap, submit, waiting), each draining its own fd, so the loop never `read`s a driver's fd; io_uring's eventfd drain moves into its `Reap`. Test: a loop with two rings wakes for each, and an un-drained ring keeps the pass from blocking.
2. **`internal/driver/rdma/verbs`**: the spike's `verbs` package with `call_amd64.s` beside `call_arm64.s`, `errno` read through libc's `__errno_location`, and `layout_<arch>.go` generated by `layout.c` (a `go generate` step run where headers exist, output committed). New dependency `github.com/ebitengine/purego` (Apache-2.0, released): the license check and `docs/tech-debts.md` only if a pre-release is needed. Tests: `TestLoadWithoutLibraryMeansTCP`, `TestNoDeviceMeansTCP`, and `BenchmarkPollCQ`/`BenchmarkPostSend` with `b.ReportAllocs` at 0 allocations, skipped without a device.
3. **TCP driver: an optional transport after the hello.** The hello gains an optional RDMA block; the TCP driver keeps the peer table, dialing, dial-at-once, backoff and PeerLost, and hands a named connection whose two hellos both carry the block to the RDMA transport, which owns the pair from then on. A dialer with a device holds its sends until the answer. Tests: the hello codec's fuzz target covers the block; `TestAPairWithoutADeviceAtOneEndStaysTCP`.
4. **The RDMA transport**: the spike's `rdmanet` pair logic (QP setup, header ring, zero-copy data SENDs, receive slots, credits in the immediate, reference-counted Reply buffers, one post chain per pair per pass), its frame decoder fuzzed, and memory registration checked against `RLIMIT_MEMLOCK` at start so a short limit means TCP with a clear message. Tests: `nettest.Run` on Soft-RoCE (`TestTheNetworkSuiteOnSoftRoCE`), `TestCreditsReturnWhenOnlyOneSideSends`, `TestAFailedCompletionIsOnePeerLost`, and a zero-allocation benchmark of a 4 KiB message.
5. **Mixed cluster**: three daemons, one without a device, the checkpoint's "negotiates per pair", run where Soft-RoCE exists: the box or a VM pair, not a GitHub runner, whose kernel may lack `rdma_rxe`.

Not tried here: the TCP connection's liveness against a peer whose QP dies but whose process lives (a QP in error with TCP still open), which the driver must turn into a PeerLost by closing the TCP side, as the spike's driver does on any failed completion; fault injection under the suite's simulator-only cases (`tc netem` on rxe's UDP port 4791 would be the tool).
