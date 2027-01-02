# Tech debts

## Version pin: Go toolchain 1.27.5 and lint tools
- **Where:** `toolchain` in `go.mod`, which CI's `actions/setup-go` also installs; the `staticcheck`, `govulncheck`, `actionlint` and `go-licenses` versions in `scripts/lint.sh`
- **Why:** the runtime behaviour the [Runtime in Go](design/modularity.md#runtime-in-go) rules are measured against (scheduler, collector) changes between releases, and each linter release adds checks, so unpinned versions would change performance or break the build without any code change.
- **Remove when:** never removed, only bumped. Bump the toolchain and the tools together, fix new findings and rerun the hot-path benchmarks in the same change.

## Version pin: shellcheck 0.11.0 on a cloud machine, whose git is too old for one test
- **Where:** `shellcheck_new` in `scripts/dev/cloud-setup.sh`; the skip of `batch-selftest.sh` in `scripts/dev/selftest.sh`
- **Why:** a cloud session's machine is Ubuntu 24.04. Its shellcheck 0.9.0 reports as an error a function defined below its first use, which is right in `lane-selftest.sh` and passes on the Mac's version; the release's file is checked by its SHA-256. Its git 2.43 has no `cherry-pick --empty=drop`, which `lane.py batch` needs and 24.04's own archive does not offer, so that test is left out there, and said so.
- **Remove when:** the image is an Ubuntu whose own shellcheck is 0.10 or newer and whose git is 2.45 or newer.

## Version pin: the previous build of the Kubernetes upgrade test
- **Where:** `prev` in `scripts/k8s-upgrade.sh`, a commit of `main`; `release` raised to 2 in the new build there, by an overlay
- **Why:** there is no release to upgrade from, and both ends of today's `main` are format level 1, so the test takes an earlier commit as the release before, one whose mounter stores what programs wrote before it stops, and gives this checkout the level the next release would have. A change of a wire or of the disk format before v0.1.0 makes the two unable to run side by side; the pin then moves to a commit after it.
- **Remove when:** v0.1.0 is tagged: `prev` is then the last release's tag, and the overlay goes once the level in `main` is above that release's.

## Workaround: the chart passes every storage node's address
- **Where:** `rock-solid.peers` in `charts/rock-solid/templates/_helpers.tpl`; `-peers` in the commands of the [upgrade guide](operator/how-to/upgrade.md), and the recipe for a moved node in [Nodes](operator/how-to/nodes.md#add-or-replace-a-storage-node)
- **Why:** a build before storage nodes reported their own addresses reads none, and its control-plane leader, which a walk restarts last, lists none. Two storage nodes restarted by then, without `-peers`, have no address for each other, and with the third still up every PG on both stops. The cost is that the entry wins over a moved node's own report, so a move restarts the other daemons, and that a node added changes every pod's spec.
- **Remove when:** the release after the first one whose storage nodes report addresses. `prev` in `scripts/k8s-upgrade.sh` is then that first release, and its walk must pass with the chart passing `cluster.peers` alone. The guide's `-peers` lines go with it.

## Version pin: `github.com/zeebo/xxh3` v1.1.0
- **Where:** `go.mod`; `ChunkID.Hash` in `internal/core/ids.go`
- **Why:** the PG hash is disk format, and XXH3-64 is not in the standard library. The module is pure Go with assembly for amd64 and matches the reference XXH3 output; its one indirect dependency, `klauspost/cpuid`, selects the assembly path.
- **Remove when:** never removed, only bumped, and only after `TestChunkIDGoldenVectors` passes on the new version, since a hash change would move every chunk.

## Version pin: `github.com/cockroachdb/datadriven` v1.0.2
- **Where:** `go.mod`; the data-driven tests and their `testdata/` files in `internal/lsm`, `internal/chunkstore` and `internal/disklog`
- **Why:** the file format and the `-rewrite` output are what the checked-in expected outputs are compared against, so an unpinned release could change how a file parses or prints and fail every case without a code change. It is the format Pebble and etcd-raft use ([Testing strategy](design/testing.md#testing-strategy)).
- **Remove when:** never removed, only bumped. A bump reruns every data-driven test without `-rewrite`, and any changed expected output is reviewed as a format change, not regenerated.

## Version pin: `go.etcd.io/raft/v3` v3.6.0
- **Where:** the `require` in `go.mod`, which the `replace` below points at `third_party/raft`
- **Why:** v3.7.0 generates its messages with `google.golang.org/protobuf`, a pointer per field: 16 allocations per message against v3.6.0's 2.7, 1.64× the CPU per proposal, and a `Storage` returning `[]*pb.Entry` that would allocate on every read of entries kept off the Go heap ([raft rounds spike](design/spikes.md#appendix-raft-rounds-spike)).
- **Remove when:** an etcd-raft release keeps messages and entries without per-field allocations, at most 3 allocations per message in `TestCostPerGroup`, which a tag update of the fork below runs with `go test ./...`. Moving to it is that tag update.

## Workaround: etcd-raft fork in `third_party/raft`
- **Where:** `third_party/raft`, a copy of etcd-raft v3.6.0 (commit `f35a0221`) that `replace go.etcd.io/raft/v3 => ./third_party/raft` in `go.mod` builds in its place; `scripts/raft-tests.sh`. `go install` refuses a module with a `replace`, so each release carries the `rock-solid` binaries `release.yml` builds, which the [install guide](operator/how-to/install.md) downloads
- **Why:** upstream draws election timeouts from `crypto/rand` behind a process-wide mutex (`globalRand` in `raft.go`), so the simulator could not replay a Raft shard from its seed ([Raft shard](design/metastore-raft.md#metastore-storage-and-raft)), and v3.6.0 lacks v3.7.0's ReadIndex retry fix. The copy's first commit is the pristine tag, and each patch is a commit of its own on top:
  - `Config.Rand`, a `math/rand/v2` source a replica draws its election timeouts from; nil keeps `globalRand`. Tested in `seeded_rand_test.go`.
  - etcd-io/raft#397, upstream commits `9b9d6ee` (its test, `TestReadOnlyDuplicateRequest`) and `63903dd` (the fix).

  Upstream main's single-voter ReadIndex fixes, #535 (`b8a3280`) and #536 (`1917bb4`, `3009105`), are left out: no daemon path calls `ReadIndex`, since reads go under leader leases ([Replica placement and replacement](design/metastore-raft.md#metastore-storage-and-raft)), and the Maelstrom harness (`tools/maelstrom`) calls it only on 3 or 5 voters, so a group of one voter (below) never meets the bug, and carrying either means carrying all three commits.
- **Moving to a new tag:** replace the copy with the new tag's tree in one commit, apply the patches still needed as one commit each, and bump the `require` in `go.mod` in the same change. The change merges only once `scripts/raft-tests.sh`, `go test ./...` and `scripts/seeds.sh` pass; a failing test blocks the move and is recorded by name.
- **Remove when:** an etcd-raft release takes a configurable random source, includes #397 and meets the pin's bar of 3 allocations per message; then the `replace` and `third_party/raft` go.

## Workaround: a control-plane group of one voter
- **Where:** `scripts/fuse-review.sh` and `scripts/posix.sh`, which start `rock-solid ctl` with one voter in `-voters`; the single-voter control planes of `cmd/rock-solid`'s process tests (`runCtl` in `node_linux_test.go`, `ctl_linux_test.go`, `admin_linux_test.go`) and of `internal/meta`'s host tests (`ctlhost_test.go`, `ctlcheckpoint_test.go`); `rock-solid ctl`, which takes a `-voters` list of any length
- **Why:** milestone 1 runs on one machine, and a lone voter elects itself and commits on its own flush, so the mount review, the POSIX suites and the process tests need no other control-plane process, and each starts at once, where a group of three waits out every voter's restart wait (`primary_lease`, 4 s) and a rate gap before its leader leases. Three voters work, renewing loop-pair leases with each other, so any process test can start a group of three, in the test process (`runVoters`) or as `rock-solid ctl` processes (`startVoters`), in place of `runCtl`; the tests of the control plane's failover already do. A group of one has no failover and loses its state with its one disk, since a lost control-plane voter is not yet replaced (**Replacing a lost control-plane voter** in the [build checklist](checklist/README.md)). A group of one voter, this one or a data group on a cluster of one metadata node (`meta.PlaceVoters` places one voter per node), is also what the etcd-raft fork above leaves exposed to upstream's single-voter `ReadIndex` bug (#535): a new single-voter leader answers a `ReadIndex` before it commits an entry of its term, so a read could miss a committed write. No daemon path calls `ReadIndex` today; the Maelstrom harness does, always on 3 or 5 voters.
- **Remove when:** the review scripts and process tests run the control plane with three voters, and `rock-solid ctl` refuses fewer than three outside tests; or, to keep a one-voter control plane for development, the fork carries #535 and #536 before anything calls `ReadIndex`.

## Workaround: LSM runs and retained Raft entries on the Go heap
- **Where:** the blocks of `run` in `internal/lsm/run.go`; the payload chunks and entry slots of `Storage` in `internal/raftshard/storage.go`
- **Why:** sorted runs and the Raft entries a shard keeps after its last compaction belong in slabs mapped outside the Go heap, as memtable pages already are ([Runtime in Go](design/modularity.md#runtime-in-go)). A run is shared by every view that holds it and a Raft entry chunk by every entry in it, so giving one back by hand needs a count of its holders, which neither keeps. Until then they are pointer-free Go slices: the collector does not scan them but counts them toward its heap goal, and frees a run once no view holds it, and a Raft entry chunk once a compaction passes its last entry.
- **Remove when:** runs are held in slabs and given back when the last view holding them closes, and the Raft storage takes its entry chunks from slabs and gives one back when a compaction passes it.

## Workaround: memtable caps not taken from the memory budget
- **Where:** `heapLimit` in `cmd/rock-solid/main.go`; each tree's memtable bound in `internal/chunkstore` and `internal/meta`
- **Why:** page slabs grow with the memtables, which flushing bounds per disk at twice `max_replay_bytes`, not with `-memory`. Slabs past the budget less the 64 MiB minimum heap leave `GOMEMLIMIT` at that floor and the process over its budget until the kernel ends it ([Runtime in Go](design/modularity.md#runtime-in-go)).
- **Remove when:** each tree's memtable cap is derived from `-memory`, so the page slabs a start can reach fit the budget less the minimum heap, and the start refuses a budget that cannot hold them.

## Workaround: a give-up's replay doubts a refill above the version it keeps
- **Where:** the `ch.Recovered > e.Version` case in `Index.revert`, `internal/chunkstore/giveup.go`
- **Why:** a build without the fix of #554 dropped a primary's held refill at a give-up in memory alone, while its log kept the record. Replaying such a log maps that refill again under later writes, so two disks would hold different bytes under one version ([Sources](design/epochs.md#recovery)). The replay lists the chunk instead, and it is refilled. It can tell only while it still reads the refill and the give-up: a disk the older build itself restarted, and then took a checkpoint of, holds the refill as its own with nothing in the log against it, and keeps it. A log this build writes never has the case, as a refill lands before the give-up is taken.
- **Remove when:** no disk can be opened whose log a build without the fix of #554 wrote: the first release that refuses the logs of `v0.0.0-edge`.

## Workaround: the recorder misses machine outputs off the devices
- **Where:** `deviceMachine.done` in `cmd/rock-solid/node_linux.go`, the one place a machine's output records reach a loop's rings (`loop.Loop.Note`); `nodeMachine` and `ctlMachine` beside it
- **Why:** the [flight recorder](design/operator-tools.md#flight-recorder-and-support-bundle) keeps Raft states and leader changes and the control plane's declarations, but only a device's replica emits output records today. The node machine and the control-plane host emit none, and no MetaStore replica's Raft state becomes an `OutRaftState` outside the conformance tests, so a bundle's recorder lines show the data path's membership and the loops' events, not the metadata groups' leadership or a `Lost`.
- **Remove when:** the node machine, the control-plane host and each MetaStore replica emit their output records (Raft state after a pass that changed it, declarations, tables committed) and their loops note them, as `deviceMachine.done` does.

## Workaround: the control-plane host's restored snapshot in its round
- **Where:** the snapshot data in `AppendRound`, `Storage.Replay` and `Storage.TakeBaseData` in `internal/raftshard`; the restore in `meta.NewShard`
- **Why:** a follower that restores a snapshot must keep it across a crash, and its data belongs in sorted runs of the replica's LSM tree, with only its index, term and configuration in the round, as a MetaStore replica on the round driver writes it ([A MetaStore replica on the round driver](design/metastore-sharding.md#metastore-sharding-and-hosts)). The control-plane host (`meta.CtlHost`) does not yet: its checkpoint names the restored keys only once its next flush writes them, so its round carries the snapshot's data, cut across as many blobs as it takes, and a replay holds that data in memory until the round's last blob arrives, keeps it in the storage beside the base it made, and the restarted replica restores its state from it before Raft hands over the entries after the base. The control-plane group's state is small and the host has a log of its own, so the round's copy costs little there.
- **Remove when:** the control-plane host restores a snapshot as `meta.RoundShard` does: its state restores the snapshot once the round is durable, its next checkpoint flushes the tree marked with the snapshot's base and has the log name that manifest in a segment header, and Raft is told the round durable only after a round durable once such a header is; then the round's record carries no data (`Round.Runs` always) and the storage keeps none.

## Version pin: TLC 1.7.4
- **Where:** `version` and `sha256` in `scripts/models.sh`, which downloads the TLC jar into `~/.cache/rock-solid` (`$XDG_CACHE_HOME` when set) and checks it against the checksum
- **Why:** a TLC release can change what a configuration explores or how fast, so an unpinned checker would move every model's state counts and `ci` times without a spec change ([Testing strategy](design/testing.md#testing-strategy)). The 1.8 line is a pre-release whose jar is rebuilt in place, so the models use no CommunityModules operator that needs it ([protocol models study](../studies/protocol-models/README.md)).
- **Remove when:** never removed, only bumped. A bump reruns every `ci` and negative configuration (`scripts/models.sh ci`, which CI runs on the change), every `deep` one (the next nightly CI run, since the pin is part of each configuration's hash) and every `heavy` one (by hand on the M4 Pro), and each must still fit its budget.

## Workaround: no simulation of `FairSpec` configurations
- **Where:** the `sim` case that lists configurations in `scripts/models.sh`
- **Why:** TLC 1.7.4's `-simulate` reports a liveness property violated whenever a random trace ends at a state with no step enabled and the property was false at the state before, though fairness lets a behavior stop there and the property holds at it. A spec of a counter `x` that a send raises to 3, each send setting a pending flag `p` that an answer clears, under weak fairness, fails `<>[](p = 0)` under `-simulate -depth 100 -seed 1` and passes exhaustively. The epoch model's `ci-asks`, `ci-answers` and `ci-answers-move` failed every nightly simulation this way, while their exhaustive `ci` runs pass, so simulation leaves out every configuration whose specification is a fair one (`FairSpec`, or `FairAt1` to `FairAt3` in `epoch_split.tla`).
- **Remove when:** a TLC release checks liveness in simulation only over behaviors fairness allows, or reports none at a terminal state; the bump then simulates the fair configurations again and checks that they pass.

## Version pin: Maelstrom v0.2.4
- **Where:** `VERSION`, `SHA256` and `JAR_SHA256` in `scripts/maelstrom.sh`, which downloads the release into `~/.cache/rock-solid/maelstrom` (`$XDG_CACHE_HOME` when set), checks the archive against `SHA256` and the jar against `JAR_SHA256` on every run; the cache key in `.github/workflows/maelstrom.yml`
- **Why:** a Maelstrom release can change the `lin-kv` workload, its nemesis or its checker, so an unpinned one could fail or pass `scripts/maelstrom.sh` without a code change.
- **Remove when:** never removed, only bumped. A bump runs the script three times, and all three must pass.

## Workaround: Maelstrom runs judged by their `results.edn`
- **Where:** the verdict checks in `scripts/maelstrom.sh`
- **Why:** Maelstrom draws its latency graphs with gnuplot, which the script does not install, and without it that checker fails and every run's overall verdict is unknown, so the script requires the workload valid and no checker invalid instead of Maelstrom's exit status.
- **Remove when:** gnuplot is installed wherever the script runs, or Maelstrom can leave out its graphs; the script then takes Maelstrom's exit status.

## Workaround: an index rebuild restarts the whole log
- **Where:** `indexBroken` and `drain` in `internal/chunkstore/store.go`
- **Why:** a rebuild reloads the runs the newest named manifest lists and replays the log after them through recovery, which only runs on a log that is not appending, so the store stops, closes its log and recovers it again, where the design rebuilds one index while the disk's other indexes serve ([The LSM tree](design/lsm-tree.md#the-lsm-tree)). A store whose disk hosts Raft shards stops instead of rebuilding.
- **Remove when:** the log can replay its records to one index while it keeps appending and the disk's other indexes serve (Shard indexes through failures).

## Version pin: GitHub Actions and Java 17 in CI
- **Where:** each `uses:` in `.github/workflows/`, pinned to a commit with its release in a trailing comment; `java-version` of `actions/setup-java` (Temurin 17) in `gate.yml`, `models.yml`, `conform.yml`, `maelstrom.yml` and `try.yml`
- **Why:** a release tag can be moved to other code, so a tag would let an action's owner change what runs with this repository's token; a commit cannot change. TLC's speed depends on the JVM, and the 600 s `ci` budget was measured on Java 17, which TLC 1.7.4 runs on.
- **Remove when:** never removed, only bumped. Bump an action to a release at least two weeks old, and Java only with a `ci` run of every model that still fits the budget.

## Workaround: `go test -p 3` in the gate's tests
- **Where:** `TEST_P` in `scripts/gate-test.sh`
- **Why:** `internal/chunkstore`'s tests peak near 4.3 GB resident, and Go's default runs as many packages at once as the runner has CPUs, 4, so three at a time keeps a runner's 16 GB clear of the heaviest packages running together.
- **Remove when:** the heaviest test package peaks under 3 GB, or the runner has 32 GB.

## Workaround: a primary's whole-chunk writes skip chunk slots
- **Where:** `writeItems` in `internal/chunkstore/store.go`, for gated writes
- **Why:** a primary's write stays unmapped until it commits and may be dropped by peering; a dropped write in a chunk slot would leave the slot held by the log while no map refers to it, and `CheckSlots` requires the two to match. So a primary logs a whole chunk as ordinary items, as many records as `max_group_commit_bytes` takes, while its members, which map as they log, still write it to a slot.
- **Remove when:** the store frees the slot of a dropped write, as it frees a slot a later write replaces; then gated whole-chunk writes take a slot like any other.

## Version pin: `case_index` folds by Go's Unicode tables
- **Where:** `foldRune` in `internal/meta/fsops.go`, which `unicode.SimpleFold` drives; `TestCaseFoldIsPinned` in `internal/meta/fs_test.go` holds a fingerprint of the fold of every rune
- **Why:** a stored `c/` key is a name's fold. A Go release that adds a case pair changes the fold of names already stored, so an unlink's `Delete(c/…)` misses the old key, which then blocks that name for good ([Key layout](design/metastore-keys.md#metastore-keys-and-transactions)).
- **Remove when:** the fold is a table the repository owns, or an upgrade that changes the fingerprint rebuilds every volume's `c/` keys. Until then a toolchain bump that fails the test is held back.

## Workaround: a store keeps every client session's newest incarnation
- **Where:** `sessions` and `SeeIncarnation` in `internal/chunkstore/store.go`
- **Why:** a store fences an older incarnation of a client session by the newest it has seen of that session, and phase 3 has no record of when a session ends, so the map keeps one entry for every session that ever wrote to the disk and grows without bound.
- **Remove when:** phase 4's session table tells a replica that a session ended, and the store drops that session's entry.

## Workaround: messages for a newer table parked without bound
- **Where:** `park` and `parked` in `internal/chunkstore/replica.go`
- **Why:** a replica keeps a message tagged with a newer table epoch than its own, with its pool buffer, until it adopts a table at least that new, and nothing bounds how many it keeps, so a client or peer naming an epoch the control plane never publishes holds pool buffers until a table that new arrives.
- **Remove when:** a table fetch from the control plane answers with its newest epoch; the replica then refuses a parked message once the newest table is older than the epoch it names, and refuses messages past a bound.

## Workaround: a mount buffers at most 32 MiB
- **Where:** `mountWriteBack` in `cmd/rock-solid/loops_linux.go` and the pool sizing in `cmd/rock-solid/node_linux.go`; `Config.WriteBack` and `room` in `internal/fsclient/writeback.go`
- **Why:** a mount's buffer lives in the [kept area](design/kept-buffers.md#the-memory), or without a holder in its loop's pool, and the chunk client copies each flush into the pool again (`Client.Write` in `internal/chunkstore/client.go`), so a mount costs twice its share. The design's `writeback_buffer` of 256 MiB would cost 512 MiB per loop, so a mount buffers 32 MiB, and a write past its share flushes its own file and goes through rather than evicting another file's partial chunk. Eight files written at once fill the share, so each of their writers [waits for its own full chunks](design/file-frontend.md#writes-and-the-write-back-buffer), where one or two have two chunks on their way. A flush whose copy finds the pool full waits for the next pass ([Errors after acknowledgment](design/file-frontend.md#client-design)).
- **Remove when:** the chunk client sends a flush from the buffer it is handed, without a copy; the share can then grow to `writeback_buffer`.

## Workaround: a primary trusts a flush's granted flag
- **Where:** `clientUpdate` in `internal/chunkstore/replica.go`
- **Why:** a client marks a flush under a space grant in the update's flags, and `write_limit` admission lets it through on that mark alone, since phase 3 has no record of which client holds which grant; a client that sets the flag wrongly can fill a disk past its `write_limit` ([Admission against `write_limit`](design/chunkstore.md#data-layer-chunkstore)).
- **Remove when:** phase 4's control-plane group gives the primary each session's outstanding grants, and the primary admits a granted flush only within its session's grant.

## Workaround: fail-slow judged on reported latencies, not in a simulated cluster
- **Where:** `TestAFailSlowDiskIsMarkedDown` in `internal/chunkstore/detector_test.go`, which feeds the detector the latencies primaries would report; `TestTheDetectorMarksAFailedDiskDown` leaves fail-slow out
- **Why:** the simulator's scheduler keeps one clock and moves it to an action's end when it takes the completion, so a disk slowed 100× delays the completions in flight on the other disks as much as its own, and no disk looks slow beside its pool.
- **Remove when:** the scheduler times each disk's completions on that disk alone; then a seeded cluster run slows one disk 100× and expects it marked down after `slow_disk_window`.

## Workaround: decoder fuzzers run with `-fuzzminimizetime 1x`
- **Where:** `FuzzDecodeRecord` in `internal/disklog/fuzz_test.go` and `FuzzDecodeMessage` in `internal/chunkstore/wire_test.go`, run by hand as `go test -fuzz … -fuzzminimizetime 1x`
- **Why:** Go's fuzzer minimizes each new interesting input byte by byte, for up to 60 s by default, before it fuzzes on, and these fuzzers' inputs are whole log records of several 4 KiB blocks, or 256-byte frames: a 30 s run at the default made 1,952 and 268,447 executions, against 5.3 and 3.2 million with minimization capped. A record's data blocks carry checksums, so the short zero-padded head `FuzzDecodeBlockMap` fuzzes cannot stand for one.
- **Remove when:** the fuzzers take inputs short enough to minimize quickly, or a Go release minimizes large inputs without stalling the run; a 30 s run at the default then makes about as many executions as one with `-fuzzminimizetime 1x`.

## Workaround: `runtime.nanotime` linked by name
- **Where:** `nanotime` in `internal/loop/epoll_linux.go`, the `CLOCK_MONOTONIC` reads that bracket each pass's clock read
- **Why:** the bracket reads `CLOCK_MONOTONIC` twice per pass and should cost no syscall; `x/sys/unix.ClockGettime` is a syscall, and `time.Since`, the runtime's suggested replacement, is banned in the loop by `tools/sansio` ([Runtime in Go](design/modularity.md#runtime-in-go)). `runtime.nanotime` is not an API, but `runtime/time_nofake.go` promises to keep it linkable with its signature (go.dev/issue/67401).
- **Remove when:** Go or `x/sys/unix` offers a vDSO `CLOCK_MONOTONIC` read; read it there. If a toolchain refuses the link first, read it with a raw syscall instead, at a syscall's cost per read (about 140 ns in the VM pause spike's guests).

## Workaround: C calls through purego and a `runtime.cgocall` trampoline
- **Where:** `github.com/ebitengine/purego` in `go.mod` and the assembly trampoline in `internal/driver/rdma/verbs` (phase 9, to be built from [spikes/rdma](../spikes/rdma/)'s `go/verbs`)
- **Why:** the RDMA driver loads `libibverbs` at run time with no cgo ([Runtime in Go](design/modularity.md#runtime-in-go)), and purego's own call allocates each time, so the data path calls C through a trampoline into `runtime.cgocall`, linked by name. `runtime/cgocall.go` promises to keep that link (go.dev/issue/67401), as for `nanotime` above. `cgocall` works only in cgo mode, which purego supplies by linking its `internal/fakecgo` into every build, on every node with RDMA or not: that sets `runtime.iscgo`, makes every thread a pthread, and reaches further runtime internals (`_cgo_init`, `_cgo_thread_start`, `_cgo_setenv`) by name. So a toolchain bump waits for a purego release that supports it, and the bump reruns the trampoline test on both architectures and the loop's hot-path benchmarks with purego linked.
- **Remove when:** Go offers an API for calling C without cgo, or the release build turns cgo on and calls `libibverbs` through cgo, at the cost of a C toolchain for every target.

## Workaround: no discard before Linux 6.12
- **Where:** `prepare` in `internal/driver/uring/sqe.go`, a device's `DiskTrim`
- **Why:** the driver discards only with the `BLOCK_URING_CMD_DISCARD` ring command, which Linux 6.12 added. On an older kernel the command fails, the header write hard-linked behind it still zeroes the segment header, and the device is never told the segment is free; a `BLKDISCARD` ioctl on a worker goroutine, its completion through the inbox, would discard there at the cost of a second completion path ([Runtime in Go](design/modularity.md#runtime-in-go)).
- **Remove when:** the oldest supported kernel is 6.12 or later; the entry then goes with nothing to remove. If an older kernel must discard first, build the worker path.

## Workaround: vectored writes pin their pages
- **Where:** `vector` in `internal/driver/uring/sqe.go`
- **Why:** a `DiskWrite` of several buffers is a plain `WRITEV`, which pins and unpins each page as a non-registered `O_DIRECT` write does, about 0.1 µs per 4 KiB page; `IORING_OP_WRITEV_FIXED` needs Linux 6.15 and every iovec inside one registered buffer ([Runtime in Go](design/modularity.md#runtime-in-go)).
- **Remove when:** the oldest supported kernel is 6.15 or later; then issue `WRITEV_FIXED` for a vector whose buffers lie in one pool region.

## Workaround: a spinning clock goroutine in the real-loop latency run
- **Where:** `realRounds` in `internal/loop/looptest/round_linux_test.go`
- **Why:** Docker Desktop's kernel (6.12 linuxkit) is built without `CONFIG_HIGH_RES_TIMERS`, so a timerfd fires on the next 1 ms tick: a 20 µs timer was 980 µs late at p50, which put the loops' proposal timers and the simulated disk's 0.95 ms completions a tick apart and measured the tick, not the rounds. A goroutine spinning on its own thread posts the proposals and writes the disk's eventfd instead, at a core's CPU, which the run subtracts.
- **Remove when:** the run moves to a Linux host or VM whose kernel has `CONFIG_HIGH_RES_TIMERS`; then the proposals come from each loop's own timer and the disk's completions from a timerfd.

## Workaround: a device's identity is its path
- **Where:** `deviceID` in `cmd/rock-solid/node_linux.go`
- **Why:** the control plane keys a disk's device by the drive's stable identity ([A disk is its log](design/epochs.md#epoch-changes-and-failure-detection)), and nothing reads a drive's World Wide Name (WWN) or serial yet, so the process hashes the path the operator gives in `-device` and relies on it naming the same drive at every start, as a `/dev/disk/by-id` link does. A path like `/dev/sdb` can name another drive after a reboot, and a drive with no unique identity is not refused.
- **Remove when:** the node reads each block device's WWN or serial, refuses a drive with none or one shared with another device, and reports that as `OpenedDisk.Device`.

## Workaround: a session heartbeat may end before its goodbye flag
- **Where:** `DecodeSessionBeat` in `internal/meta/nodewire.go`
- **Why:** an upgrade moves the voters first, so a leader of the new build hears daemons built before the [goodbye](design/sessions.md#goodbye). Refusing their heartbeats would fence each of them after `dead_wait` and fail every program on its mount. A heartbeat without the byte means "not leaving".
- **Remove when:** v0.1.0 freezes the wire format: require the byte, and delete `TestAHeartbeatOfABuildBeforeTheGoodbyeIsNotLeaving`.

## Workaround: no admin authentication
- **Where:** the operator name in `ctl/audit/` entries (`cmd/rock-solid`'s `operator`), and `rock-solid ui`'s `--actions` gate (`newUI` in `cmd/rock-solid/ui.go`, [Actions](design/operator-tools.md#actions))
- **Why:** v1 trusts the cluster network and no daemon port authenticates ([Goals](design/overview.md#goals)), so nothing can tell who sent a command. A UI bound off localhost therefore serves actions only when asked to, and the audit log records the name the operator's machine declares.
- **Remove when:** daemons authenticate: then the UI's actions carry the operator's credential, the leader names the verified operator in each audit entry, and `--actions` goes.

## Workaround: a comment that still names docs/design.md
- **Where:** `internal/chunkstore/admission_sim_test.go`
- **Why:** it names a section "in docs/design.md", which is now split into `docs/design/`. A change to a path in `scripts/conform-paths` reruns conformance, so a comment-only fix would cost a full run.
- **Remove when:** the file changes for another reason: point its comment at the section's file in `docs/design/` in that change, and delete this entry. `internal/meta/testdata/key_golden.txt` is frozen and keeps its pointer; spikes and studies are records of their commit and keep theirs.

## Workaround: files over the size limit
- **Where:** the allowlist in `scripts/sizes.sh`: `docs/glossary.md` and 20 Go files, the largest `internal/chunkstore/store.go` at 2,984 lines, in order of size
- **Why:** they passed 60 KiB of Markdown or 1,000 lines of Go (tracked files outside `third_party/`, `spikes/` and `studies/`, generated Go aside) before the rule, and splitting a file that open branches edit costs each of them a conflict, so each waits for a time no branch touches it. The allowlist holds each to its size then.
- **Remove when:** the allowlist is empty. Split a file at its own topics (a type and its methods, a group of tests) when no open branch touches it, largest first, and remove its line in the same change.

## Workaround: the splitter kept for branches made before the split
- **Where:** `tools/docsplit` and `scripts/docsplit`
- **Why:** a branch made while the design and the checklist were single files rebases with `scripts/docsplit rebase`, which replays its commits through the splitter; the tool does nothing on today's layout.
- **Remove when:** no open branch was made before the split commit; then delete both.

## Workaround: CSI mounts are a client daemon per volume
- **Where:** `internal/csi/mounter.go`; `rock-solid csi mounter` in `cmd/rock-solid/csi.go`
- **Why:** a daemon mounts one volume, given at its start, and a session ends its re-registration once, which is right for one mount ([key layout](design/metastore-keys.md#metastore-keys-and-transactions)). So the node's mounter runs `rock-solid node -role client -mount` per staged volume, each a session with a node ID drawn from the node's name and the volume, which two mounts of a cluster share with odds of about n² ÷ 2³² for n mounts. Two daemons on one node ID would share a node in the control plane's heartbeats and session table, so `ControllerPublishVolume` claims each ID and refuses the second mount, whose pod then waits with the claim's owner in its event.
- **Remove when:** a daemon serves several mounts on one session. The mounter's socket call stays; its children go. That daemon must find every one of its mounts ended before it says [goodbye](design/sessions.md#goodbye), since they share the session.

## Workaround: a settle's purge entry that names no space still reads (#501)
- **Where:** `DecodePurge` in `internal/meta/fs.go`, which refuses any other entry that frees nothing
- **Why:** builds before #501's fix could put one for a file cut to nothing under a settle, and refused to read it, which left the file stuck. Reading it lets a truncate or an unlink go through and the purger remove it.
- **Remove when:** no supported upgrade starts from a build without `ErrSettled` (`internal/meta/settle.go`); then such an entry is damage as any other.

## Workaround: CSI DeleteVolume leaves the volume's chunks and record
- **Where:** `Controller.DeleteVolume` in `internal/csi/controller.go`
- **Why:** DeleteVolume marks the record deleting and removes the volume's `fs/{volume}/` range (`FS.DeleteVolume`), but no storage node runs a `chunkstore.Sweeper` or drops the record yet, so a deleted volume's chunks keep their space and its record stays, deleting, for good.
- **Remove when:** the **Volume record dropped** item lands: every disk of the pool sweeps the volume and `FS.DropVolume` removes the record.

## Workaround: the kill suite excuses a page PostgreSQL fills from its own memory (#624)
- **Where:** `scripts/posix-kills-stale.py`; `pg_stale` in `scripts/posix-kills.sh`; the `STALE` arguments of `scripts/posix-kills.py`
- **Why:** PostgreSQL 16 to 19 keep the buffer of a block whose read failed, with the page it held before. When a daemon's crash lost a table's last blocks, the next extension takes that buffer for the new block without clearing it (`ExtendBufferedRelShared` in `bufmgr.c`), so rows of another table appear in this one. A plain file system that fails the read and then has the file shorter gives the same. The script proves each such page from the log: its bytes carry the checksum of an older version of the page they came from, which no write puts on a disk. Rows no client sent and `pg_amcheck` faults on such a page of `seen` are excused and counted; a lost transaction never is. A page that was unchanged in memory carries its own checksum, as one our client misplaced would, so it still fails the run.
- **Remove when:** the suite's PostgreSQL clears such a buffer, or a killed daemon loses no write (#497).

## Version pin: MkDocs, Material for MkDocs and Markdown extensions
- **Where:** `pins` in `scripts/docs-site.sh`
- **Why:** the docs site is built with `mkdocs build --strict`, and a new release of the theme, Python-Markdown or an extension can change rendering or add warnings that fail the build on a push to main. Material for MkDocs reaches end of life in May 2027, with Zensical as its successor.
- **Remove when:** never removed, only bumped, with `uvx --with mkdocs-material --with mdx-truly-sane-lists mkdocs build --strict` clean at the new versions; move to Zensical before Material's end of life.

## Workaround: GitHub's list rules recreated in the docs build
- **Where:** `separate_lists` in `scripts/mkdocs_hooks.py`; `mdx_truly_sane_lists` in `mkdocs.yml`
- **Why:** the Markdown is written for GitHub, where a list nests at 2 spaces and a list item may follow a paragraph line directly. Python-Markdown nests at 4 and folds such an item into the paragraph, so the build adds the extension and a blank line before each such item.
- **Remove when:** the site's renderer follows CommonMark's list rules.

## Workaround: a lock's grant drops the file's pages, through the holder (#676)
- **Where:** `granted` and `DropDone` in `internal/fsclient/locks.go`; `internal/frontend/fuse/drop_linux.go`; `Mount.Drop` and `late` in `internal/sim/fuse.go`
- **Why:** Linux stores an attribute answer's new `mtime` before it drops the pages, so a second reader in between gets old bytes under the lock ([The page drop of a lock's grant](design/lock-page-drop.md)).
- **Remove when:** the oldest supported kernel lets no reader see the new attributes before the old pages are gone: `TestAKernelPageDropLeavesNoOldBytesToReadersAtOnce` then logs 0 old reads with the attributes dropped alone. The grant then drops the attributes only, from the loop, and the kernel keeps the pages of a file no other node wrote.

## Workaround: a read beside an unsynchronized write held off (#185)
- **Where:** `TestAReadAfterAWriteWhosePageLeftTheCacheReturnsItBesideALaterWrite` skipped in `internal/fsclient/open_test.go`; the own-writes check's `droppedReads` and `ReadBack` in `internal/fsclient/runchecks_test.go`
- **Why:** a page read back old in a write's fill window stays cached when the kernel discards the attribute answer that carries the new `mtime`, or until the thread that took it drops the page, a Tier 1 limit no daemon answer can close ([What Tier 1 leaves open](design/fill-window.md#what-tier-1-leaves-open)).
- **Remove when:** the oldest supported kernel drops a write-through `WRITE`'s pages again after its reply; then unskip the test, remove `droppedReads` and `ReadBack`, and check seeds 1543 of `TestAMountsHistoriesKeepTheirInvariantsAcrossCrashes`, 1551, 322195185660 and 105831600025 of `…WritingBack`, 322229350369 and 322229350478 of `TestTheMountsAdoptionRunKeepsItsInvariantsWritingBack` and 1135 of `TestTheMountsLapseRunKeepsItsInvariants` pass.

## Workaround: model passes under whole-model keys
- **Where:** `WHOLE_KEYS` and `keys DIR whole` in `scripts/gate-plan.sh`, with their case in `scripts/gate-branch-test.sh`
- **Why:** up to 2026-12-17 a pass was cached under a hash of every module of its model, which a hash of the modules its check reads never matches, so epoch's, voters' and compare's 313 configurations, some 4,700 cpu-minutes, would run again though nothing they read changed. A pass under such a key counts for a configuration whose key is still the one it has at 1181121a3, the last commit with them.
- **Remove when:** a gate dispatched on main with `recheck`, on a night with idle runners, has saved every configuration's pass under its own key.
