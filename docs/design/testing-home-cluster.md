# Home cluster: three unlike machines under load

Continues [Testing strategy](testing.md#testing-strategy).

`scripts/home-cluster.sh` runs a rock-solid cluster on three machines at home, a Linux arm64 VM and two amd64 laptops on Wi-Fi, or on three nodes of one Linux machine, for a set time under load and trouble, then checks it and leaves nothing behind. It tests what the simulation cannot hold: real networks, clocks, disks and kernels, machines that sleep, and arm64 beside amd64. A person starts it when its answer is needed: no schedule and no gate runs it, since a laptop comes and goes and a red run would hold up work it says nothing about. It gives no speed figure but the stalls.

## Before a run

`scripts/home-cluster.sh check`, typed on the machine that starts the run, changes nothing and says for each machine whether it takes part and whether it can mount. At least two must mount. Everything the run puts on a machine is one folder, `~/rs-home-cluster`, and it opens no port to the network. On a laptop nothing runs as root.

**The VM on the Mac.** `scripts/dev/rs-ci.sh up` starts it; the run does not.

**A laptop with Ubuntu.** Ubuntu forbids ordinary users the user namespace that a mount without root needs; until it is allowed, the laptop only stores and votes. On the laptop, note the number the first command prints, usually 1, then allow it:

    sysctl -n kernel.apparmor_restrict_unprivileged_userns
    sudo sysctl -w kernel.apparmor_restrict_unprivileged_userns=0

Undo it after the run with the number you noted; a restart undoes it too. Until then every program on the laptop may make such namespaces, which Ubuntu forbids because kernel bugs are reached through them.

    sudo sysctl -w kernel.apparmor_restrict_unprivileged_userns=1

When its owner logs out while the Wi-Fi is down, systemd ends the laptop's part of the run. If that may happen, look whether lingering is on, and turn it on. Undo it with `disable-linger`, but only if the first command said `no`.

    loginctl show-user $USER -p Linger --value
    sudo loginctl enable-linger $USER

**A laptop with Windows (WSL2).** Its kernel has no such rule, so there is usually nothing to do. If `check` says that `/dev/fuse` is closed, type `sudo chmod 666 /dev/fuse` in WSL; `wsl --shutdown` undoes it. WSL keeps its files in one disk file on `C:`, which grows with the run and stays grown when the run's folder is gone. To shrink it, close everything in WSL, then in PowerShell as administrator, with your distribution's name from `wsl -l`:

    wsl --shutdown
    (Get-ChildItem HKCU:\Software\Microsoft\Windows\CurrentVersion\Lxss | Where-Object { $_.GetValue("DistributionName") -eq "Ubuntu" }).GetValue("BasePath")
    diskpart

and in `diskpart`, with the folder that was printed: `select vdisk file="FOLDER\ext4.vhdx"`, `attach vdisk readonly`, `compact vdisk`, `detach vdisk`, `exit`.

**Every laptop.** Plug it in: one that runs on its battery is refused. In its power settings, let it never sleep while plugged in, and note what was set. Leave the lid open: a closed one may sleep, which makes the run wait for it, or not sleep at all and grow hot in a bag. A night ends by 07:00, whatever it has done by then; `--by HH:MM` sets another time, and a run that cannot end by its time does not start. A night needs ten hours with its checks, so start it before 21:00 or give fewer `--minutes`.

**To take a laptop away** before the run is over, type `scripts/home-cluster.sh down` and wait until it returns: the checks may take an hour. Ctrl-C in the run's own terminal and then `down` skips them. A laptop that was taken without either stops everything by itself after 30 minutes awake without the Mac, and keeps its folder until `down` reaches it again.

## A run

1. `check` prints what each machine can do and lacks, and changes nothing; `run` begins with it.
2. Each machine's share is booked in its resource ledger, so other runs keep off it; the run waits for room for an hour, or with `--by` as long as it can still end in time. Three voters, three storage nodes over a file each in a three-copy pool, and one mount per machine that can mount come up.
3. The load runs on every mount, the faults come on a schedule drawn from the printed seed, and any wrong byte, any error no fault explains, any daemon that exits by itself, and any load silent for five minutes ends the run.
4. The load stops, then the checks: the joined history keeps close-to-open; every mount reads the same tree, read again with each storage node stopped in turn, so that each copy is shown not to be needed; every acknowledged small file and SQLite commit is there; `rock-solid audit` and `facts --diff` find nothing, which covers the [replica comparison](metastore.md#metadata-layer-metastore) of the metadata; `inspect` reads each stopped disk.
5. Every machine's logs are fetched to the machine the run was started on, then everything the run put on the machines is removed. A failed run's folders stay for `rock-solid inspect` until `down`, and so does a folder whose logs did not come: `down` fetches before it removes, and only `down --wipe` removes logs nobody has.
6. One screen says PASSED, FAILED or INCOMPLETE, with how many of the planned faults took hold, the rounds each load did, the three longest stalls and the fault each fell in, and where the logs are. A failure also prints the cluster's status, one placement group's and each disk's own view, whether a mount still reads, and how short of processor, disk and memory each machine was. A hosted runner, whose disk goes away with it, prints the logs packed.

INCOMPLETE names what was not seen: a load ended early, a plan of faults of which none took hold, a machine away for over ten minutes, a load that did nothing, a history or a log that did not come, or a machine with fewer than 100 reads held to another's close. A read is held to a close when the clocks put that close before the read's open; without that order an older version would pass unnoticed, so such reads prove nothing.

| Suite | Lasts | Load | Faults |
| --- | --- | --- | --- |
| `short` | 30 min | Every mount writes and reads the same files in turns (`tools/filehist`), and `fsx` on a file of its own where it is built | One storage daemon killed |
| `night` | 8 h | That, and a git clone with its `fsck` and a Go build, `rsync` with a compare, directories of small files each fsynced, SQLite from every mount in one database | One every 10 to 20 minutes: a voter, storage or client daemon killed, a machine cut off, a machine paused, a slow disk; each kind on each machine before one comes twice |

`fsx` takes itself for its file's only writer, so the load that shares files is `filehist`: under a file's `flock` a host reads the file whole, then writes it whole under a new writer ID, while others read it without the lock. Each word names its writer and place, so `sim.CloseToOpen`, the check the simulated mounts use, judges the joined history.

## Decisions

- **The machines talk through ssh tunnels of the machine that starts the run.** Every daemon listens on its own machine's loopback, and each machine sees the others' ports there too, so one address list serves all. It needs no port opened, crosses the NAT a VM sits behind, and keeps daemons, which take any connection ([no authentication in v1](operating.md#the-collector)), off the home network. A cut is that machine's tunnel stopped with `SIGSTOP`, silent as a dead link, then ended after 10 s, with no root and no effect on the ssh the run is steered by. The end stands for the [user timeout](modularity.md#network-the-tcp-driver) of the daemons' TCP: through a tunnel their connections end at an `sshd` beside them, which goes on answering, so without it a dead machine would hold its callers as long as a hung process does. A machine that falls asleep loses its tunnel after the same 10 s of silence. The route costs an extra hop through the controller, and packet loss reaches the daemons as delay only. Rejected: direct addresses with firewall rules for the cut, which need root on each laptop and an open port.
- **One agent per machine, not one ssh per command.** The agent starts the daemons and loads inside one capped systemd scope and a mount namespace of its own, so its mounts vanish with it. It outlives a dropped ssh.
- **Each machine ends by itself.** The agent stops everything at the run's latest end, after 30 minutes without a controller, or when less than 5 GB stay free on its disk (15 GB on `C:` under WSL). It waits for no load: one that waits for the mount in the kernel cannot be killed before the client daemon is gone, so the daemons end first and the scope's last processes with the agent. Should the agent hang or die, systemd ends the scope 30 minutes after the run's latest end. Both ends are set by the machine's uptime, as its clock may be wrong and it may first wait for room; systemd leaves out the time it sleeps.
- **A laptop runs nothing as root, whatever its `sudo` allows.** The project's own VM and the nodes of one machine do, for the slow disk, the network namespaces and a mount made as production makes it. The agent runs what its socket is sent, so only the run's owner can open that. Loads keep the mount's root as their user everywhere: a file of another user has no owner inside a laptop's user namespace, which could then not write it.
- **On one machine, each node is a network namespace** on a bridge in a hub namespace, as the [soak cluster](testing-clusters.md#consistency-checks-real-clusters-and-ci) has them, and a cut is a link taken down. The same program with `--hosts "local local local"` is what the soak can move to.
- **Stamps are mapped by round trips once a second** over the steering ssh, which a cut leaves alone. An operation's start is bounded by the round trips before it and its end by those after it, allowing the clocks to part by 500 ppm. Each bound also holds when the machine slept in between, as `CLOCK_MONOTONIC_RAW` then stops and the controller's does not.
- **A fault excuses errors only on its own machine's mount,** until a minute after it heals: a client daemon killed, a machine cut off, paused or gone may lose its session, whose open files then fail with `EIO`. A voter's or a storage node's kill, or trouble on another machine, must cost waiting only. A lock that a troubled machine holds may be reported busy anywhere. One consequence has another name: a call in hand when its session ends fails with `EIO` though it may have happened, and git's checkout, silent about that, makes the file again and says `File exists`. That text alone, from a clone, is excused when the client daemon reports that its session was replaced after the clone began; the verdict counts it.
- **No fault excuses wrong bytes.** A tool's failure is excused only when its output names a failed call, such as an I/O error, a dropped connection or a busy lock, and nothing in it speaks of a mismatch or corruption. Any other failure ends the run. A file that is there and later is not is judged the same way: each shared file is made once and never removed, so an open that misses it after its first close, or finds another inode under its name, breaks the history.
- **A silent machine stops the clock, never the run.** While the load runs, a machine asleep is waited for: no fault begins, and the time the cluster has to get healthy starts again when the machine is back. Once the load has ended, ten minutes of silence, or an agent that is no more, as after a reboot, ends the wait and the run is INCOMPLETE. Every other wait has a limit of its own and says what it waited for. Rejected: failing the run, since a closed lid is no fault of the software.
- **A process is stopped only when it is shown to be the run's.** The agent, its daemons and a start that still waits in a ledger bear the run's own unit name; a tunnel's `sshd` is known by its number together with its start time and the boot. A number in a file alone may be anyone's after a reboot.
- **A mount needs root or a user namespace.** A machine without either serves as storage and voter alone, and the run says so.

## What it cannot tell

- A paused machine is `SIGSTOP` for every process: its kernel, clocks and disks go on. Only a laptop's lid tests real sleep, and a run takes one closed by hand as a machine gone.
- A slow disk is a cap on reads and writes a second (cgroup `io.max`), which needs root: it is slow, never failing or corrupting.
- Disks are files on the machines' file systems, so a power cut tests that file system's journal too.
- A history violation shorter than the clocks' uncertainty goes unseen; the verdict prints that uncertainty.
