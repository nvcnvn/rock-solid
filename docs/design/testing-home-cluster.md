# Home cluster: three unlike machines under load

Continues [Testing strategy](testing.md#testing-strategy).

`scripts/home-cluster.sh` runs a rock-solid cluster on three machines at home, a Linux arm64 VM and two amd64 laptops on Wi-Fi, or on three nodes of one Linux machine, for a set time under load and trouble, then checks it and leaves nothing behind. It tests what the simulation cannot hold: real networks, clocks, disks and kernels, machines that sleep, and arm64 beside amd64. A person starts it when its answer is needed: no schedule and no gate runs it, since a laptop comes and goes and a red run would hold up work it says nothing about. It gives no speed figure but the stalls.

## A run

1. `check` prints what each machine can do and lacks, and changes nothing; `run` begins with it.
2. Each machine's share is booked in its resource ledger, so other runs keep off it. Three voters, three storage nodes over a file each in a three-copy pool, and one mount per machine that can mount come up.
3. The load runs on every mount, the faults come on a schedule drawn from the printed seed, and any wrong byte, any error no fault explains, any daemon that exits by itself, and any load silent for five minutes ends the run.
4. The load stops, then the checks: the joined history keeps close-to-open; every mount reads the same tree, read again with each storage node stopped in turn, so that each copy is shown not to be needed; every acknowledged small file and SQLite commit is there; `rock-solid audit` and `facts --diff` find nothing, which covers the [replica comparison](metastore.md#metadata-layer-metastore) of the metadata; `inspect` reads each stopped disk.
5. One screen says PASSED, FAILED or INCOMPLETE, with the faults, the rounds each load did, the three longest stalls and the fault each fell in, and where the logs are. A machine away for over ten minutes or a load that did nothing makes a run INCOMPLETE: silence is no pass.

| Suite | Lasts | Load | Faults |
| --- | --- | --- | --- |
| `short` | 30 min | Every mount writes and reads the same files in turns (`tools/filehist`), and `fsx` on a file of its own where it is built | One storage daemon killed |
| `night` | 8 h | That, and a git clone with its `fsck` and a Go build, `rsync` with a compare, directories of small files each fsynced, SQLite from every mount in one database | One every 10 to 20 minutes: a voter, storage or client daemon killed, a machine cut off, a machine paused, a slow disk; each kind on each machine before one comes twice |

`fsx` takes itself for its file's only writer, so the load that shares files is `filehist`: under a file's `flock` a host reads the file whole, then writes it whole under a new writer ID, while others read it without the lock. Each word names its writer and place, so `sim.CloseToOpen`, the check the simulated mounts use, judges the joined history.

## Decisions

- **The machines talk through ssh tunnels of the machine that starts the run.** Every daemon listens on its own machine's loopback, and each machine sees the others' ports there too, so one address list serves all. It needs no port opened, crosses the NAT a VM sits behind, and keeps daemons, which take any connection ([no authentication in v1](operating.md#the-collector)), off the home network. A cut is that machine's tunnel stopped with `SIGSTOP`, silent as a dead link, then ended after 10 s, with no root and no effect on the ssh the run is steered by. The end stands for the [user timeout](modularity.md#network-the-tcp-driver) of the daemons' TCP: through a tunnel their connections end at an `sshd` beside them, which goes on answering, so without it a dead machine would hold its callers as long as a hung process does. A machine that falls asleep loses its tunnel after the same 10 s of silence. The route costs an extra hop through the controller, and packet loss reaches the daemons as delay only. Rejected: direct addresses with firewall rules for the cut, which need root on each laptop and an open port.
- **One agent per machine, not one ssh per command.** The agent starts the daemons and loads inside one capped systemd scope and a mount namespace of its own, so its mounts vanish with it. It outlives a dropped ssh, and stops everything once it has heard no controller for 30 minutes.
- **On one machine, each node is a network namespace** on a bridge in a hub namespace, as the [soak cluster](testing-clusters.md#consistency-checks-real-clusters-and-ci) has them, and a cut is a link taken down. The same program with `--hosts "local local local"` is what the soak can move to.
- **Stamps are mapped by round trips once a second** over the steering ssh, which a cut leaves alone. An operation's start is bounded by the round trips before it and its end by those after it, allowing the clocks to part by 500 ppm. Each bound also holds when the machine slept in between, as `CLOCK_MONOTONIC_RAW` then stops and the controller's does not.
- **A fault excuses errors only on its own machine's mount,** until a minute after it heals: a client daemon killed, a machine cut off, paused or gone may lose its session, whose open files then fail with `EIO`. A voter's or a storage node's kill, or trouble on another machine, must cost waiting only. A lock that a troubled machine holds may be reported busy anywhere.
- **A mount needs root or a user namespace.** A machine with neither serves as storage and voter alone, and the run says so.

## What it cannot tell

- A paused machine is `SIGSTOP` for every process: its kernel, clocks and disks go on. Only a laptop's lid tests real sleep, and a run takes one closed by hand as a machine gone.
- A slow disk is a cap on reads and writes a second (cgroup `io.max`), which needs root: it is slow, never failing or corrupting.
- Disks are files on the machines' file systems, so a power cut tests that file system's journal too.
- A history violation shorter than the clocks' uncertainty goes unseen; the verdict prints that uncertainty.
