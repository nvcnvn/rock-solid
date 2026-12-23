# Rock-solid against NFS and Longhorn RWX

**What it does to the server it runs on.** `scripts/rwx-bench.sh` starts, through sudo, an NFS server of its own and our daemons in
network namespaces named `rwx<pid>-*`, mounts their volumes under `/tmp/rwx.<pid>.*`, and fills up to about 80 GiB of the drive
under test; `--check` says how much. No port, address, service or setting of the host changes, except with Longhorn: a
namespace and a storage class in k3s, an address in 10.77.0.0/24 on a link of its own, and a page cache emptied before each
cold read. When it ends, fails, is interrupted or loses its terminal, it removes all of that itself, in up to a few minutes. Two
things stay: its output in `~/rwx-bench` (tables, logs, flight recorders) and the kernel's `nfsd` module until the next boot.

A `kill -9` or a reboot gives it no time to. After a `kill -9` everything above is left: root's daemons, the NFS server, the
namespaces, the mounts and the data. After a reboot, the data and what Longhorn holds. The next start, and `--check`, refuse
while any of it is there and print the commands that remove it; what is in k3s they look for only with `longhorn` in
`SYSTEMS`. A closed ssh ends the run, so start a full one in `tmux`.

**What this is.** `scripts/rwx-bench.sh` measures [the v0.1.0 bar](../design/roadmap.md#the-v010-bar): the workloads of a
Kubernetes RWX volume, from two clients at once, on rock-solid and on the NFS mount a user would come from, and how long I/O
stops when what serves the data is killed. Its report opens with the page to read in a minute: each workload under 80% of
NFS's speed, worst first, with what an operation there costs above one of NFS's; the longest stall of each kind of kill; and
how long the first `create` waits after everything was restarted. Below it are the full tables: speeds, stalls, what one
operation costs each system (requests, flushes, bytes and drive time, cpu by daemon) and where rock-solid's cpu goes.

**How the bar is read.** Each round of a workload is held against NFS's of the same round. Under 80% in every round is
*below*, in none *within*, and in some *undecided*: that row needs more rounds (`REPS`). A median of three alone would call a
workload at 85% below the bar in about a third of the runs when they spread by 20 to 30%. A report with fewer than three
rounds of anything opens with NOT A RESULT. Warm reads are printed and not counted: NFS answers them from the server's memory,
and rock-solid's storage nodes cache no data by design.

**What it is not.** A figure for a cluster. Every system runs on one machine and one drive, joined by virtual links:

- No wire. A network adds its round trip to each RPC of NFS, and to rock-solid's messages, which go to the copies side by
  side. A FUSE request adds none: it goes from the client's kernel to the daemon on the same machine.
- One drive for all copies. A cluster gives each copy a drive; here `rs3` queues three of each write and flush on one.
- A failure is a process that ends. A dead machine or a cut cable is noticed later, by a timeout instead of a closed
  connection. The NFS server is even stopped in order and started again at once, where a cluster's takes as long as its pod
  does to return: this favours NFS.
- A few minutes on young volumes. How each system slows as it fills and ages is
  [another run's](fuse-single-node.md) question (`AGE`).

**What is compared.** Each system runs alone, in turn, and each round starts with another one, so the drive's slow spells and
the state the last system left it in fall on all of them.

| | server | copies | when it is killed |
|---|---|---|---|
| `nfs` | knfsd, NFSv4.2, `sync` export of a directory on the drive's ext4 | 1 | stopped in order, started again at once |
| `rs1` | one storage node on a file on that ext4 | 1 | started again at once |
| `rs3` | three storage nodes, each with a control-plane voter | 3 | stays dead; each round once the machine whose voter leads the control plane, once another |
| `longhorn` | Longhorn's share-manager pod, NFSv4.1, on k3s | 1, or `LONGHORN_COPIES` | pod deleted by force |

`rs1` against `nfs` is the price of our path, `rs3` against `rs1` the price of the copies. NFS and rock-solid flush the drive
for each `fsync` and `O_DIRECT` write. Longhorn does not: its iSCSI target answers a flush without passing it on and its
replica writes `O_DIRECT`, so on a drive with a volatile write cache its durable writes skip what the others pay, and a power
cut may lose them (read from its source, not measured). The NFS server's page cache is the other large difference: reads are measured with it empty of the file
(cold) and full (warm). Which of the two a user sees depends on whether the files in use fit the server's memory. Pages the
clients' own kernels cache serve both alike.

What a flush costs is the drive's: one that says it has no volatile write cache is sent none, and the report says so.
Consumer NVMe drives without power-loss protection, as the SYS-2 box's, pay for each.

**Running it.** By hand, never from a gate or a schedule; `scripts/rwx-bench.sh --check` says what the machine lacks. A full
run takes about an hour and a half of a quiet machine and `--short`, whose numbers are not results, under 15 minutes. It
keeps two cpus free for whatever else the machine serves, and refuses to start a turn while others use more than half a
core; what wakes in the middle of a turn is not noticed and shows only as rounds that differ. A daemon that ends by itself ends
the run with its name and the end of its log, as a pool with a copy missing would look faster than it is. Start it as a user with
sudo, not as root, which Postgres refuses. The kernel's own workers (the NFS client's, ext4's journal, writeback) are not held off those two cpus, slightly in
NFS's favour. It refuses a `RS_BENCH_DIR` on the file system of `/`, which is where a drive not mounted leaves it, unless
`ON_ROOT=1`. NFS and rock-solid need no Kubernetes; Longhorn needs a k3s with it installed on the same machine, its data path
on the same drive. Longhorn 1.13.1 finishes every workload on Linux 7.0; on 1.10.1 Postgres stops at its first start there, its
NFS server answering a `stat` with an error.

## Entries

None yet: each full run adds one here, with its commit, machine and the report the script prints.
