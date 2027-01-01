# Getting started

This tutorial runs a whole rock-solid cluster on one Linux machine, without Kubernetes: one control-plane
voter, one storage node whose disk is a file, and a filesystem volume mounted at `/mnt/rs`. You write a
file to it, then read the cluster's health with `rock-solid status`. It takes about ten minutes. Nothing
here survives the loss of the machine: it is for learning the commands, not for data.

You need:

- Linux 6.12 or later, amd64 or arm64, with io_uring enabled (`sysctl kernel.io_uring_disabled` prints 0)
  and FUSE loaded (`sudo modprobe fuse`).
- Root, through `sudo`: the storage node opens its disk with `O_DIRECT` and mounts through `/dev/fuse`
  ([RHEL and its relatives](how-to/troubleshoot.md#sudo-cant-find-rock-solid)).
- `curl`, to download the binary.
- About 5 GiB free under `/var/lib`.

## 1. Get the binary

```console
$ V=v0.0.0-edge A=amd64
$ U=https://github.com/nvcnvn/rock-solid/releases/download/$V
$ curl -fL -O $U/rock-solid-linux-$A -O $U/SHA256SUMS
$ sha256sum -c --ignore-missing SHA256SUMS
$ sudo install -m 755 rock-solid-linux-$A /usr/local/bin/rock-solid
```

On arm64, set `A=arm64`. `v0.0.0-edge` is a development build of `main`, replaced on every push to it,
with no compatibility promise; once a release is tagged, set `V` to it.

`rock-solid` with no arguments lists every command; the [command line reference](reference/cli.md) has
them with their flags.

## 2. Give the storage node a disk

A storage node formats a device only if its first 64 MiB read as zeros, so it never overwrites a drive
that holds something. A file `fallocate` or `truncate` has just made reads as zeros:

```console
$ sudo mkdir -p /var/lib/rock-solid /mnt/rs
$ sudo fallocate -l 4G /var/lib/rock-solid/disk1
```

On a real host you name a whole drive by its `/dev/disk/by-id/` path instead, after zeroing its first
64 MiB ([Which drives a node formats](how-to/disks.md#which-drives-a-node-formats)).

## 3. Start the voter and the storage node

Both run as root in the background of this shell, so let `sudo` ask for your password now rather than
stop a background job on its prompt:

```console
$ sudo -v
```

The control-plane voter keeps the cluster map: the pools, where each piece of data lives, which disks
are up. Its first start with `-format` creates its log file:

```console
$ sudo rock-solid ctl -node 1 -voters 1=127.0.0.1:7000 -disk /var/lib/rock-solid/ctl.disk -format \
    -admin 127.0.0.1:9401 > ctl.log 2>&1 &
```

The storage node serves the disk, and with `-mount` it is also the client that mounts volume 1 at
`/mnt/rs` once the volume exists:

```console
$ sudo rock-solid node -node 2 -ctl 1=127.0.0.1:7000 -listen 127.0.0.1:7100 \
    -device /var/lib/rock-solid/disk1 -admin 127.0.0.1:9400 -mount 1:/mnt/rs > node.log 2>&1 &
```

Node IDs are yours to choose, each used once. The admin ports (9401 and 9400) are where `rock-solid
status` reads each daemon's own report.

## 4. Create a pool and a volume

A pool says how many copies of the data to keep and where. With one disk there is room for one copy:
preset `none`. The command fails until the voter has elected itself and the disk has joined, so retry it;
a `waiting:` line or two before it takes is expected:

<!-- output: exact -->
```console
$ until rock-solid pool 1 -ctl 1=127.0.0.1:7000 -preset none; do sleep 2; done
rock-solid: waiting: refused: pool 1: chunkstore: too few failure domains for the pool's width: no disk has joined yet; the cluster is still starting, so run the command again in a few seconds
pool 1 set
```

Then a 1 GiB filesystem volume in that pool. It is volume 1, the one the node waits to mount:

<!-- output: exact -->
```console
$ rock-solid volume create -pool 1 -size 1073741824 -ctl 1=127.0.0.1:7000 -peers 2=127.0.0.1:7100
volume 1 created
```

## 5. Write a file

<!-- output: exact -->
```console
$ until mountpoint -q /mnt/rs; do sleep 1; done
$ echo hello | sudo tee /mnt/rs/hello.txt
hello
$ cat /mnt/rs/hello.txt
hello
$ df -h /mnt/rs
Filesystem      Size  Used Avail Use% Mounted on
rock-solid:1    1.0G  4.0K  1.0G   1% /mnt/rs
```

`df` shows the volume's 1 GiB size: a volume's size is a quota on the sum of its files' sizes.

Start a program that uses the volume only once `mountpoint -q /mnt/rs` succeeds, after a restart too: while nothing is
mounted there, `/mnt/rs` is an ordinary directory of this machine, so files written to it stay on its own disk, no other
node sees them, and the next mount hides them.

## 6. Read the cluster's health

Your times, release, applied index and table will differ from these:

<!-- exits: 1 -->
```console
$ rock-solid status --nodes 127.0.0.1:9401,127.0.0.1:9400 --kubectl none
default · 2026-12-07 14:39:30 UTC · read 2 of 2 nodes
releases  1 (sha-c3ff02d5) on node-1, node-2 · format level 1
DEGRADED
Data is safe: of the PGs known, every chunk has two clean copies or the one its pool keeps. metadata group 2: 1 of 3 voters placed, so one node stopping leaves it without a majority: a cluster needs three nodes that hold metadata.
→ next: rock-solid explain group 2
now
  ■ metadata group 2: 1 of 3 voters placed, so one node stopping leaves it without a majority: a cluster needs three nodes that hold metadata · group_short
      → bring a voter's node back · rock-solid explain group 2
coming up
  nothing
nodes     1 up
pgs       128: 128 with all copies, 0 short, 0 at risk, 0 unavailable, 0 unknown; 0 recovering
groups    1: 0 healthy, 1 short or without a majority, 0 halted; control plane: leader under its lease
mounts    1: 1 working, 0 cut off, 0 waiting or failed, 0 not read (CSI), 0 on nodes this collector can't reach
map       the leading voter node-1's, applied index 13, table 7
```

**DEGRADED** is expected here: file metadata lives in a metadata group, which wants three voters on three
nodes that hold metadata, and this cluster has one. On three storage nodes the same steps read
**HEALTHY**.

`status` reads every daemon's admin port directly, sets each report beside the cluster map, and prints one
state with the sentence behind it, the items under **now** and **coming up**, each with what to do and the
command that explains it, and a summary. Its exit code is the state (here 1, Degraded). `--nodes` names
where to start reading; after its first full read `status` saves the node list and finds the nodes again
by itself. [Troubleshoot](how-to/troubleshoot.md) walks through the output.

### The same in a browser

In a second terminal, run `rock-solid ui --nodes 127.0.0.1:9401,127.0.0.1:9400 --kubectl none`. Open the URL
it prints, and click an item under **Now** to see why the cluster is degraded. Ctrl-C ends it.
[What each page shows](how-to/monitoring.md#in-a-browser).

## Clean up

```console
$ sudo umount /mnt/rs
$ kill %2 %1
$ sudo rm -rf /var/lib/rock-solid
```

## Next

- [Install on Kubernetes](how-to/install.md): three hosts, the CSI driver, ReadWriteMany volumes for pods.
- [Overview](concepts/overview.md): what the voter, the storage node and the client each do.
