# Troubleshoot

**When:** `rock-solid status` prints anything but HEALTHY, or an alert fired. Steps 1 to 4 walk through
reading a cluster that is not healthy; [Problems and fixes](#problems-and-fixes) lists symptoms by what you
see.

`status` answers two questions first: is the data safe, and what to do next. Everything below it is the
evidence. You follow it down with `explain`, one thing at a time, until the cause is plain. Each command
reads every daemon's admin port directly, so it works with the control plane down, Kubernetes down or half
the nodes off; run it from any machine that reaches the admin ports.

The outputs on this page come from a test cluster of three voters (node-1 to node-3) and three storage
nodes (node-4 to node-6, node-5 with two disks), one pool of three copies, after node-6 stopped. They are
checked against the current build, so they read exactly as yours will.

## 1. Read the state

<!-- run: node-down -->
```console
$ rock-solid status
default · 2026-12-01 09:00:32 UTC · read 5 of 6 nodes
releases  1 on node-1, node-2, node-3, node-4, node-5; node-6 (can't reach)
DEGRADED
Data is safe: of the PGs known, every chunk has two clean copies or the one its pool keeps. 6 PGs with fewer clean copies than they should have. Next: rebuild of 6 PGs on disk 4 (node-6) starts 2026-12-01 09:10:21 UTC unless it returns.
→ next: rock-solid explain pg 1.1
now
  ■ 6 PGs with fewer clean copies than they should have · pg_short
      → wait for recovery · rock-solid explain pg 1.1
  ■ metadata group 8: short a voter: 2 of 3 up · group_short
      → bring a voter's node back · rock-solid explain group 8
  ■ node-6 is down in the cluster map · member_down
      → bring the node back before its refill starts · rock-solid explain node node-6
coming up
  ■ rebuild of 6 PGs on disk 4 (node-6) starts 2026-12-01 09:10:21 UTC unless it returns · rebuild_pending
      → bring the disk back before its rebuild starts · rock-solid explain disk 4
nodes     2 up, node-6 down (cluster map); can't reach node-6
pgs       8: 2 with all copies, 6 short, 0 at risk, 0 unavailable, 0 unknown; 0 recovering
groups    1: 0 healthy, 1 short or without a majority, 0 halted; control plane: leader under its lease
mounts    0: 0 working, 0 cut off, 0 waiting or failed, 0 not read (CSI), 0 on nodes this collector can't reach
map       the leading voter node-3's, applied index 19, table 8
```

Read it top down:

- **The state** is the worst that applies: HEALTHY, DEGRADED, AT RISK, UNAVAILABLE, SAFETY CHECK FAILED or
  NOT ENOUGH READ ([Health states](../reference/health.md)). DEGRADED means fewer copies than the pool
  wants, but every chunk still has two clean ones: nothing is lost if one more thing fails.
- **The sentence** says whether the data is safe, the next deadline and the first command to run.
- **now** lists the rules firing on what was read; **coming up**, what happens next unless something
  changes. Each item ends with its rule's ID (`pg_short`), the same name the alert carries, and the
  `explain` command that says more.
- **can't reach** is this machine's view: it got no answer from node-6. **down (cluster map)** is the
  control plane's: it stopped hearing node-6's heartbeats. Here both agree. A node you can't reach that the
  cluster map holds up is usually your network, not the cluster.

## 2. Explain a PG

A PG (placement group) is the unit that holds a share of a pool's data on a few disks, one copy each.

<!-- run: node-down -->
```console
$ rock-solid explain pg 1.1
PG 1.1  2 of 3 clean copies, degraded
from     its primary's report
state    active; min_live 2, 2 members up
primary  acting: disk 3 (node-5), the first member up
copy                   mark         data          recovery source
disk 3 (node-5)        up, primary  clean         yes: up, holds every kept version clean
disk 4 (node-6)        down, copy   -             no: down, silent; recovery reads only up members and those down for a full log; it rejoins at its next normal heartbeat
disk 1 (node-4)        up, copy     clean         yes: up, holds every kept version clean
next     rebuild of 6 PGs on disk 4 (node-6) starts 2026-12-01 09:10:21 UTC unless it returns
raw      interval 3
```

The PG still takes reads and writes: it is `active` with two members up, at its `min_live` of 2. Writes
go to the two up copies. The copy on disk 4 is missing what was written since node-6 stopped, and the PG
fills it in when the disk returns.

## 3. Explain the disk: when does the rebuild start?

<!-- run: node-down -->
```console
$ rock-solid explain disk 4
disk 4  down, on node-6
state    degraded: down in the cluster map
down     since 2026-12-01 09:00:21 UTC
cause    silent: no heartbeat for node_down_after, or no answer to a probe
rejoin   at its next normal heartbeat
heard    2026-12-01 09:00:16 UTC, 1 marks within flap_window
writes   not reported: its node was not read, or its report does not name it
now      6 PGs with fewer clean copies than they should have
now      node-6 is down in the cluster map
next     rebuild of 6 PGs on disk 4 (node-6) starts 2026-12-01 09:10:21 UTC unless it returns
pgs      1.1 1.2 1.3 1.5 1.6 1.7
if lost  every PG it holds keeps two clean copies or more
```

A down disk is not a lost one. The cluster waits `refill_after` (10 minutes) for it to come back, since a
reboot is far more common than a dead drive, then rebuilds its copies on other disks. Your choices:

- **It is coming back** (a reboot, a cable): do nothing, or hold the rebuild for longer with
  [`node hold`](nodes.md#a-node-is-down).
- **It is gone for good:** start the rebuild now with [`node refill`](nodes.md#a-node-is-down).

## 4. Before you touch another node

With node-6 down, stopping node-5 would leave some chunks with one copy:

<!-- run: node-down -->
```console
$ rock-solid node safe-to-stop 5
node-5: not safe to stop
  PG 1.3: node-5 holds its last clean copy
  PG 1.7: node-5 holds its last clean copy
  metadata group 8: stopping node-5 leaves 1 of 3 voters up, no majority
```

Its exit code is 0 for yes and 1 for no, for scripts. [Stop a node for maintenance](nodes.md#stop-a-node-for-maintenance)
uses it.

## Other states

- **AT RISK:** one more failure loses acknowledged writes, such as a chunk with one clean copy, or a
  degraded PG whose remaining copy is on a failing disk. Don't stop or drain anything; `explain` the item,
  and if a disk is failing, replace it once the PG has its copies back.
- **UNAVAILABLE:** some data can't be read or written. A PG below `min_live` stops its writes until a
  member returns or a rebuild adds one; its down members are refilled after `degraded_refill_after`
  (1 minute) rather than 10. Its reads stop too.

    - **What goes on:** files whose data is in other PGs. Their reads, writes, `fsync`, `close` and opens take
      their usual time.
    - **What waits, with no error, and ends by itself once the PG is back:** a read or write of data in the
      stopped PG, and the `fsync` or `close` of a file with such a write not yet done. A file is spread over the
      PGs in pieces of 4 MiB, so a large file has data in most of them.
    - **When healthy files wait too:** the kernel keeps 64 places for each mount's background requests, such as readahead
      and asynchronous direct I/O. Once the stopped PG holds all 64, as one program at a queue depth of 64 can make it, these wait for
      every file of the mount: reads and writes with `O_DIRECT`, reads that miss the page cache, page faults that have to read the file, and the
      `fsync` or `close` of a file with mapped changes not yet written. Reads from the page cache, `open`, `close`, a `write()` without
      `O_DIRECT` and the `fsync` after it go on.
    - **On a pool whose `pg_count` was raised,** a mount started since then, or whose node daemon restarted
      since, stops all its writes to that pool, and so their `fsync` and `close`, once 4,096 chunk writes were
      sent after one that waits for the stopped PG. Bring that PG back, and the writes go on by themselves. Don't
      remount: the new mount has the same limit, and the writes that wait may be lost.

  A metadata group without a majority, or the control plane without a leader for longer than a failover, pauses
  every mount's writes.
- **A metadata replica stopped** with "the log it saved on this disk can't be read back whole": it serves
  nothing, and its disk and the rest of the node keep working. While most of its group is up, the
  cluster replaces it by itself after `refill_after` (10 minutes); without a majority, bring the group's
  other nodes back first, and never format their disks.
- **Unfound chunks:** a PG lists chunks that no disk up can prove whole, after disks were lost or passed a lost record (below).
  `explain pg` names them and which disks could still hold them. Bring a disk back if you can. If none
  will return, [give them up](disks.md#give-up-chunks-no-disk-holds).
- **A disk past a lost record** (`disk_lost_record`): a restart found a log record it could not read
  on that disk, or one that an earlier restart had misread and gone on without, and its PGs don't trust what the disk says until each decides again. The disk
  gives the record up for good: the node's log and, with the node stopped, `rock-solid inspect` name it and each
  block that may have held it or a newer one, counted in 4 KiB blocks from the start of the device, not of the log. A
  later restart does not bring the record back. If another disk holds what the record held, the PGs take it from
  there; if none does, that write is lost. The one exception is damage in two places of the log at once, after
  which a restart may bring the record back without saying so ([#491](https://github.com/nvcnvn/rock-solid/issues/491)). Deciding needs
  another member of each PG up; usually it clears by itself within seconds. If a PG stays stuck, `explain disk`
  names it and `explain pg` says what it needs. If it waits on disks that are off, bring one of them back.
  If those disks are dead, [declare them lost](disks.md#replace-a-dead-disk), then run `rock-solid pg give-up`.
  If every disk left passed a lost record, bring back any other member that is off, or declare it lost
  if it is dead. Then run `rock-solid pg give-up`: it [goes on with what they hold](disks.md#give-up-chunks-no-disk-holds). Never declare a disk lost that is up: it
  may hold the only copy. Chunks that no disk left can prove complete stay unfound until a second give-up.
- **A disk rebuilding its index** (`disk_rebuilding`): the disk's store found its chunk index damaged
  and rebuilds it from its log. It serves nothing meanwhile, so its PGs run a copy short, and its lost
  PGs aren't known until it finishes. It clears by itself in about the time a restart of the node
  takes; if it stays, take a [support bundle](#collect-a-support-bundle).
- **A truncate waits for another node** (`purge_stalled`, "it waits for node-4 ... to drain"): node-4 has the
  file open and must finish its writes of it before the cut data is freed, and a write that extends the file
  waits too; the line says what holds node-4 up, so bring back the disks of the PG it names, or, if it says that
  PG is active, check that node's network to the PG's primary. If it says that the control-plane leader refused
  to evict node-4, whose daemon restarted, check the storage nodes named after "not yet": node-4 serves again
  once they reach that leader.
- **A metadata group waits for the session table** (`sessions_behind`, "its leader has held clients' requests
  for ..."): another node lost its session, a node's daemon restarted, or a volume is being deleted, and the
  group's leader must hear so from the control plane before it serves on. It takes milliseconds; if it lasts, bring the control plane back, or fix the network between
  the leader's node, which `explain group` names, and the control plane. Changes to files wait meanwhile and none is lost.
- **A deleted or truncated file's space can't be freed yet** (`purge_stalled`, "it can't free chunk 4 of inode
  0x2a"): a write that extends that file waits; other files are not held up. The line says why:
  - *The PG does not serve*, or *no disk that is up holds the chunk's newest copy*: bring back the disks
    `explain pg` names. If none will return, you can [give the chunks up](disks.md#give-up-chunks-no-disk-holds),
    but that takes every unfound chunk of the PG, those of files still in use too, which lose their last writes.
    When only a deleted file waits, and nobody needs its space, leave it.
  - *The PG refuses to free it*: one of its disks is full. [Add a disk](disks.md#add-a-disk) to the pool, so that chunks move off it.
  - *The PG is active but does not answer in time*: its disks are all there. Check the network from the node the
    line names to the PG's primary, and that node's disks for a slow one.

  It clears within seconds once the PG takes the request again, or within a few minutes when several PGs were slow.
- **A file's purge entry can't be read** (`purge_stalled`, "it can't read the purge entry of inode 0x2a"): the metadata
  group's leader found a note of space to free that its version can't read, and keeps it. A truncate of that file fails
  with `EIO`, a write that extends it waits, and deleting it frees no space; reads and other files are not affected. If
  the node the line names runs an older version than others, upgrade it. Else take a
  [support bundle](#collect-a-support-bundle) and open an issue. Deleting the whole volume still frees all of its space.
- **A deleted volume's space can't be freed yet** (`sweep_stalled`, "deleted volume 3: disk 1 (node-1) can't free
  chunk 4"): one of the volume's PGs does not take the request. The rest of the volume and other deleted volumes are freed
  meanwhile. The line says why, as for a deleted file above, and what to do is the same. It clears within a few
  minutes once the PG takes the request.
- **SAFETY CHECK FAILED:** the [auditor](../reference/health.md#safety-check-failed) saw something the
  protocol forbids. Take a [support bundle](#collect-a-support-bundle) before anything else, and open an
  issue with it.
- **NOT ENOUGH READ:** this machine reached too few nodes to tell a current cluster map from a stale one.
  Check that it reaches the voters' admin ports (`--nodes`, `ROCK_SOLID_NODES`).

## Disagreements between nodes and the cluster map

`rock-solid facts` sets every node's own report beside the cluster map and prints each disagreement that
outlived the deadline the protocol gives it, hiding the ones still settling. A row marked `act` is one
nothing in the cluster will resolve; `never` is a fact the protocol forbids. `rock-solid facts <node>`
prints one node's whole report as JSON.

## Problems and fixes

### sudo can't find rock-solid

`sudo: rock-solid: command not found` after installing to `/usr/local/bin`: on RHEL and its relatives,
`sudo`'s `secure_path` leaves that directory out. Write `sudo /usr/local/bin/rock-solid`.

### go install fails

`go install` can't build `rock-solid`, as `go.mod` replaces etcd-raft with `third_party/raft`. Build from
a clone with `CGO_ENABLED=0 go build -trimpath -o rock-solid ./cmd/rock-solid`.

### The install's pool Job never finishes

`helm install` fails in its post-install hook, or the pool Job keeps retrying. `kubectl -n rock-solid
logs job/rs-pool-1` says why.

**`with drives yet to join the pool would get too few placement groups for good: 3 drives of node 11 under format`:**
the pool is sized by the number of drives, so it waits for every drive you gave a running node until the drive has joined or
failed. The Job goes on by itself for over an hour, also
after Helm gave up with `timed out waiting for the condition`; once `rock-solid status` shows no drive that
formats or is held and the pool is there, run `helm upgrade` with the same file, so that Helm records the release as
deployed. What follows the colon says what each node waits for:

- `3 drives of node 11 under format`, or `still being read` for the moments before and `just opened` for those after: wait. See
  [A new drive that is still formatting](#a-new-drive-that-is-still-formatting).
- `node 11 waits for /dev/sdb, which is mounted at /mnt/old`: something else holds the drive, and the pool waits until it lets go. If the
  drive belongs to the node, stop the holder. If it is the wrong drive, take it off the node's devices and restart the
  node. See [A drive that something else holds](#a-drive-that-something-else-holds). The mount point can be pasted into bash or zsh as it
  is, `$'...'` too. One the line has no room for is only in the node's log.
- `node 11 waits for /dev/sdb, which something else holds`, with no more after it: the node still looks for the holder, a few seconds after its
  start. Run the command again to read what it found. If the line stays so for a minute, the search is stuck on
  a mount that does not answer, so look [on the host itself](#a-drive-that-something-else-holds).
  A node you stop then may not exit, even after `kill -9`, until that mount answers or you force it off with `umount -f`.
  Stop what uses the mount before you do: `umount -f` can break it for them even where it says `target is busy`, and writes not synced yet can be lost.
- `node 11 waits for /dev/sdb, which something else holds that this daemon cannot see (a mount or a process of the host, swap, another
  container, or a killed daemon's last I/O)`: a storage pod sees neither its host's mounts nor its processes. Look
  [on the host itself](#a-drive-that-something-else-holds), then do as above.
- `the leader waits up to 5 s to hear from node 11, which may have new drives`: run the command again. With nothing else to wait for, the line
  starts `the pool may get too few placement groups for good`. The control plane has just started, changed its leader or lost touch with the
  nodes, and goes on without a node that says nothing for 5 seconds. If that node is down and is to come back with new drives, start it first.
- `the leader started or lost touch with the nodes and waits 6 s more for each to speak, as one may have new drives`: run the command again
  after that. The wait is as long as the leader heard nothing of most nodes, 2 to 8.5 seconds. It starts again each time their connections
  fail or the leader stands still, but ends once the leader has heard nodes for 17 seconds in all; with
  connections that fail over and over that took up to 75 seconds in our tests.
  To make the pool sooner, give `-pg-count`, reckoned as below. A node that has no disk in the cluster yet and is not running then is not
  waited for: start every node before you make the pool.
- `the leader hears no storage node, and those that run may have new drives`: no node has reported to the leader for 2 seconds. This does not end by
  itself. Start the nodes, or mend the network between them and the control plane, then run the command again; or give `-pg-count`.

Of each kind the line names 8 nodes or drives and counts the others. A pool that needs more nodes than the leader has heard from is refused
with `too few failure domains`, whatever these still format: start the missing nodes, then run the command again.

To go on without a drive that hangs or stays held, or without waiting for the nodes, make the pool by hand with the count the finished cluster needs, the
smallest power of two that is at least 100 × drives ÷ copies: `rock-solid pool 1 -ctl $CTL -preset rep3 -pg-count 512`
for 12 drives and three copies.

When it is waiting for drives, `rock-solid disk failed -ctl $CTL` lists each
drive a node would not format (`$CTL` as in [Check health](install.md#4-check-health)): see [the next entry](#a-drive-a-node-would-not-open). After fixing a drive,
delete its storage pod (`kubectl -n rock-solid delete pod -l rock-solid.io/node=<id>`) and run `helm
upgrade` with the same file.

### A drive a node would not open

The install's pool Job never finishes, or a node starts with a disk missing.

```console
$ rock-solid disk failed -ctl $CTL
```

It lists each device a node left failed at start, with its path, the reason, and whether the drive ever
held rock-solid data. Zeroing a drive destroys whatever it holds, so go by that last clause:

| Line ends | Means | Do |
| --- | --- | --- |
| `it never held rock-solid data` | The node found the drive blank and its format failed: the drive is too small, or a write failed | Fix the cause or take the drive off the node's devices; zeroing it loses nothing |
| `it may have held rock-solid data` | The node found no rock-solid superblock and something else on the drive (`disk holds no valid superblock but is not blank: byte <n> is not zero`), or could not open or read it: a partition table, filesystem or RAID superblock on a drive you just gave it, a rock-solid disk whose superblocks were damaged past recognition, or a wrong path | A drive new to the cluster whose old contents you don't need: [zero its first 64 MiB](disks.md#add-a-disk), and restart the node. If the line names a RAID superblock near its end, stop the node first, as it holds the drive open, run `wipefs -a <drive>`, and start it. A wrong path: fix it. `0 bytes`: the drive shows no capacity; look at it with `lsblk`, and restart the node once it shows its size. Any other: a dead disk, below |
| `it held rock-solid data`, after `unsupported format version` | A rock-solid disk of another format version: written by a newer build, or by an older one this build no longer reads | Start the node on a build that reads it; never zero a drive the cluster still needs. To retire it, zero its first 64 MiB once `status` lists no unfound chunk |
| `it held rock-solid data`, after `the device shrank since its format` | A rock-solid disk on a partition, logical volume or LUN made smaller since its format | Grow the device back to its size at format and restart the node; never zero it |
| `it held rock-solid data`, after `which recovery never chooses between` | More than one superblock where the copy can sit, with block 0 unusable: a damaged copy beside a valid one, or a disk formatted again after a resize, which keeps the old format's copy | Put the device back to the size of its last format if you know it; no command picks between the copies yet, so otherwise a dead disk, below. Never zero it |
| `it held rock-solid data`, after `was not written: block <n>` | The drive takes neither reads nor writes in that 4 KiB block, which the node must write over before it may use the disk: the drive has no spare blocks left to put in its place, or the link to it failed | Restart the node once: after a failed link the disk opens with all it held. If the line comes back, the drive is worn out: a dead disk, below |
| `it held rock-solid data`, after `which may hide one, failed its read: block <n>` | One 4 KiB block can't be read, mostly right where the log ends, as a power cut in the middle of a write can leave it. The rest of the disk is sound, or has lost one more record, but that block may hold the newest write, or a metadata change this node confirmed, so the node doesn't open the disk without it | Restart the node once: after a failed link the disk opens. If the line comes back, or `log corrupt` comes in its place, the disk's data is given up but the drive may be good: follow *A dead disk* below, then zero the drive and add it again, as a drive puts a spare block in place of a bad one when it is written. If blocks go bad again, replace the drive. Don't write over the block yourself: the disk would then open without the write and not say so |
| `it held rock-solid data` | A rock-solid disk whose log can't be opened (`log corrupt`, `failed its read: block <n>` after any other words, block 0 damaged beside a valid copy, or superblocks that hold rock-solid's mark but are damaged), or one the control-plane leader refused (`its node opened it, and the control-plane leader refused its log`): declared lost, or from another cluster | A dead disk, below |

A dead disk that held this cluster's data may hold the last clean copy of some chunks. Don't zero it:
`rock-solid explain disk <id>` says what it holds and when its rebuild starts, and
[Replace a dead disk](disks.md#replace-a-dead-disk) says what to do. Zero it for reuse only after it is
declared lost and `status` lists no unfound chunk.

### A drive that something else holds

`status` says `node-2 waits for drive <path>, which something else has held for 40s`. The node could not
open the drive because another program has it open. It tries again ten times a second and takes the drive as soon as it is free, so
don't restart the node; its other drives serve meanwhile.

- **For a few seconds after a crash or `kill -9`:** nothing to do. Linux keeps a killed daemon's drives
  until their last I/O has ended.
- **For 30 seconds or more:** the node's log names the holder it found as it started. If it says that the daemon cannot see it, run
  `sudo fuser -v <path>`, `lsblk <path>` and `swapon --show` on the host itself, not in a container. It
  is a second rock-solid daemon on the same drive, a mounted filesystem, swap, or a RAID or LVM volume. If the
  drive belongs to this node, stop the holder. If not, take the drive off this node's devices: a node that
  waits for another daemon's drive takes it when that daemon stops.
- **None of these names a holder:** Linux still waits for the killed daemon's I/O, so the drive itself
  is not answering. Look at `dmesg`, and treat it as [a dead disk](disks.md#replace-a-dead-disk) if it stays.

The rest of the cluster counts such a drive as silent: it is marked down after 5 seconds, and its copies are
rebuilt elsewhere only when a dead disk's would be. A new drive that is held is no disk of the cluster yet; until it joins, or is taken off
the node, `rock-solid pool` makes a new pool only with `-pg-count`.

### A new drive that is still formatting

`status` notes `node-3 has been formatting drive <path> for 2m10s`. The node discards the whole drive before
it uses it, which takes seconds on most drives and minutes on a large or slow one. The drive gets its disk
ID and joins the cluster when that is done. Don't restart the node meanwhile: it would start the format over.

`node-3 has been formatting drive <path> for 12m0s, its I/O unanswered for 1m0s` (or `recovering`, for a
drive already in use) is a finding: the drive has stopped answering. Look at `sudo dmesg` and `sudo smartctl
-a <path>` on that node. If it stays so, take the drive off the node's devices and replace it: [a dead
disk](disks.md#replace-a-dead-disk).

### A program gets an input/output error (EIO)

`rock-solid explain mount <namespace/pod>` (or the volume's number) lists the calls that mount failed since its daemon
started, by reason, with the newest one's file and how long ago it was:

```text
failed   2 calls with an error, the last 41s ago, at 2026-12-01 09:08:19.412 UTC (GETATTR of inode 0x2a): the host was suspended while the call was under way; the program may try again
resumed  43s ago, at 2026-12-01 09:08:17.390 UTC: its host was suspended for 35s, so the kernel dropped its cached attributes of 3 files
```

The kernel asks for a file's attributes (`GETATTR`) before an `lseek` to its end and before some reads, so such a call
shows as one. `find <mount> -xdev -inum <number>` names the file (`$((0x2a))` turns the inode into the number). The daemon's log has the
same lines, at most one a minute per reason. For a Kubernetes volume the log is the place to look, as its mount daemon
has no admin port: `kubectl logs` of the client pod on the program's node.

No line near the time of the error means that the mount's daemon did not fail the call. If the daemon was killed around then,
the kernel failed the calls it could no longer hand over. A `restart` line gives the time the daemon that runs now took
the mount over, and an error before it is the kernel's or the daemon's before it. Try the call again.

### A read fails with EIO and status names lost blocks

A block whose every other copy was read and found bad too, or holding other data, is lost: `status` shows
its disk as at risk and names the chunks (volume, inode and chunk index) that hold such blocks, and a read
of one fails with `EIO`. Restore the files of those inodes from a backup, or write the data again; a
write over a lost block clears it. A block whose other copies sit on disks that are down or unreachable
is not counted lost: the next read or scrub pass tries it again. The daemon forgets lost blocks when it
restarts, and the scrub's next pass finds them again
([Read repair and scrub](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/chunkstore.md#read-repair-and-scrub)).

### SQLite says "database disk image is malformed"

SQLite gives this error for a damaged file, and also when a read of a healthy one fails with `EIO`. The
second is what to expect after a node was cut off, asleep or stopped for longer than its session lease:
files opened before that fail with `EIO` ([Guarantees and limits](../concepts/guarantees.md)). Don't
delete or restore the database on the message alone.

1. Stop the program, and every other one that uses the database.
2. Copy the database, and its `-journal` or `-wal` file if there is one, before anything opens it again:
   the next program that does applies that file and deletes it.
3. Check the database:

```console
$ sqlite3 <database> "PRAGMA integrity_check"
```

`ok` means the file is whole, and an interrupted transaction was rolled back: start the program again.
Anything else is damage: keep the copies, and [collect a support bundle](#collect-a-support-bundle).

### rsync says a file differs after a node was cut off

`rsync --checksum` lists a file as different (`>fc........`) when it could not read the copy, and still
exits with 0, so a compare that ran while the node lost its session can name files that are right. Run the
same compare again: a file it no longer names was only a failed read, and one it still names is different.

### A file's reads fail with EIO after lost writes

The node was cut off from the cluster, the pool was full, or the daemon crashed and no other took over within about
10 seconds, while the mount still held writes to the file that no `fsync` had
covered. Those writes are gone. Reads of the file on that node, and `lseek` to its end, fail until an `fsync`
of the file has reported the loss, because the bytes on the disks are older than what the program was told it
wrote. `ls -l` works, and may show the older size.

`status` lists the mount (`mount_unreadable`). `rock-solid explain mount` and the daemon's log name each file by
its inode, with the command to run.

**The command,** on the mount's node, once for each file named:

```sh
find <mount path> -xdev -inum <inode> -exec sync -d {} ';'
```

- It prints an input/output error. That is the report, so the error means it worked; `find` itself exits 0.
- Programs that open the file from then on read what reached the disks. One that had it open, such as
  `tail -f`, must open it again: restart it.
- Keep the `-d`. On Ubuntu 26.04 `sync` without it reports nothing.
- If it prints nothing, the file was removed, or its loss is reported already.
  A file removed on another node leaves the list within 30 seconds.

A program that restarts by itself does not get past this alone unless it syncs its files before it reads them.
PostgreSQL does; SQLite does not. If a pod keeps failing with I/O errors, run the command.

**PostgreSQL:** restart it. Its start syncs every file before it replays its log, so no committed row is lost.

- Without a restart, transactions that touch the file fail (`could not read block`), and new connections too if
  the file is a catalog's, until a checkpoint's `fsync` reports the loss and PostgreSQL recovers by itself. Do
  not wait for it. On a busy server that takes up to about twice `checkpoint_timeout`. On an idle one, or when
  the log repeats `could not seek to end of file`, as with a table over 1 GB, it does not end by itself.
- Restart it before you run the command above on its files, never while it runs. PostgreSQL 16 and later have a
  fault that such a loss can meet: when a table lost its last blocks and PostgreSQL adds a block again without
  having restarted, it can put a page of another table there. A restart rules it out. When PostgreSQL recovers by
  itself, a few hundred milliseconds remain in which it can happen.
- Look in its log for `page <n> of relation "<table>" should be empty but is not`. After that line the table can
  hold rows of another table, and page checksums do not show it. Check it with `pg_amcheck --heapallindexed`, and
  restore the table from a backup.
- If the mount loses writes again during that recovery, PostgreSQL exits (`shutting down due to startup process
  failure`) and the next start succeeds. Something must start it: Kubernetes does by default, a systemd unit
  needs `Restart=on-failure`.
- Keep these three settings at their defaults. `recovery_init_sync_method=fsync`: with `syncfs` a start syncs
  nothing on a mount, and fails on one file after another. `full_page_writes=on`: recovery repairs half-written
  pages from it. `data_sync_retry=off`: with `on` PostgreSQL goes on after a failed `fsync`, and committed rows
  are lost.

**SQLite in WAL mode:** if the daemon and the program both stopped, every open can answer `disk I/O error`
until you run the command, however often the program restarts. Stop every program that uses the database, run
the command on each of its files that `explain mount` names (the database, its `-wal`, its `-shm`), and start the
programs again.

- With `synchronous=NORMAL` this is what to expect after such a loss, and the last commits before it may be
  gone, as after a power cut. With `synchronous=FULL` it is rare, and no commit is lost.
- WAL mode works on one node only: [Guarantees and limits](../concepts/guarantees.md).
- If only the daemon stopped, the running program can get one I/O error. Restart the program then, in any journal
  mode: the next sync succeeds, and going on can leave older rows in the database. With `synchronous=NORMAL` SQLite
  may keep the error to itself, so use `FULL` where a program must hear of a lost commit.

### A disk's segments stay in use after a delete

Deleted data leaves the pool's stored and free figures and its disks' fill as soon as the delete is made,
but the disk segments it took come free only when the disk gets round to them: a whole 4 MiB chunk's slot
once the disk has logged about `max_replay_bytes` (64 MiB) more of other writes, or at once when the disk
runs short of free segments, and its segment once all 16 of its slots have; a segment of smaller writes
when the cleaner takes it, which it does only once the disk is short. So a nearly empty disk shows its
segments in use long after a delete; the fill is what `write_limit` counts. `explain disk` says how many
chunk slots wait for the replay floor and about how much more log frees them, its `slots` line the slots
in use and those emptied but not given back, and its `streams` line the live blocks of the hot, cold and
metadata streams, the MetaStore's Raft blobs among them (`facts`: `segments` and
`replay_floor.waiting_slots`)
([why](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/on-disk-format.md#chunk-slots)).

### A disk has no room for its own log

`explain disk` says `last failed writes for want of a free segment`, or counts checkpoints that failed. A
checkpoint is how a disk saves its indexes, so that it can use older parts of its log again. On a full disk one
can fail, and nothing is lost by it: what it would have saved is still in the log. The disk tries again by itself
once a segment is free. If the last failure is old, there is nothing to do. If its time keeps moving, the disk is
full, and writes that need it fail until it has room:

- **Delete files you don't need.** The disk's cleaner turns what they held into free segments.
- **Add a disk or a node to the pool**, and part of this disk's data moves there
  ([Add or replace a storage node](nodes.md#add-or-replace-a-storage-node)).

`explain disk`'s `cleaner` line says what keeps segments from the cleaner; if it names a write or a replica that
waits for another node, bring that node back first. Restarting the daemon frees nothing. Never format the disk or
zero it to make room: it may hold the last clean copy of some chunks.

### I/O hangs on a mount after its mounter restarted

A mounter restarted while requests waited on its mount, such as during [Add or replace a storage
node](nodes.md#add-or-replace-a-storage-node), can leave them hung. So can the end of a mount's daemon and
its descriptor holder at the same moment, as when a node's `rs-csi-node` pod is killed, if a program was just taking a
file's lock: the mount then hangs instead of ending. Abort the mount's connection on that
node (`echo 1 > /sys/fs/fuse/connections/<n>/abort`) and restart its pods. Restart mounters while no I/O is
stuck on their mounts.

### The log says that a lock can leave an old size

`mount /data: a lock taken here can leave the node with an old size of a file that another node changed`: locks on
this mount keep other nodes out as always, but after one the node may still go by the file's old size. Two nodes that
append to one file under its lock can then read a record wrong. They can lose one if the program also writes the file
through a shared mapping (`mmap`), and in rare cases if another process reads the file without the lock. Without a
holder that can ask, this is left only for a file that another node shortened, or that a process here read without the
lock. The line ends with the reason:

- **No descriptor holder:** run `rock-solid holder -socket=<path>` beside the daemon, and start the daemon with
  `-holder=<path>`. While a holder restarts the line can come and go.
- **The holder could not ask the kernel:** run it as root with the capability `CAP_DAC_READ_SEARCH` (Docker leaves
  that out unless you add it), in the PID namespace the mount was made in or one inside that, where it sees the mount under the same path as the daemon.
- **The holder is of an older release:** upgrade it. On Kubernetes it runs in the `rs-csi-node` pod, which
  `rock-solid upgrade` restarts after the daemons.

The Helm chart's pods meet all of this. Once it is right, the log says `a lock taken here now learns the file's size`.

### Writes are slow and links close for want of a buffer

`rock-solid explain node node-<id>` shows lines such as `link to node-7: closed 12 times for want of a buffer, the last
3s ago`, and mounts take many seconds to write. The clients send more than one of the node's disks can take, and
wait in line for it. Every mount gets its turn and no data is at risk. A mount that waits longer than 8 s
reconnects and keeps its place, which is what the count shows. Opening files, listing them and reading from
that disk can take from 10 seconds to a minute while the overload lasts.

Don't restart the node or the mounts: that frees no disk time. Look for what keeps the disk busy with
`rock-solid explain disk <id>`, such as a rebuild, which ends by itself, or a drive slower than the others,
which you can [replace](disks.md). If neither is the cause, write from fewer clients at a time or add disks.

`status` can also raise `buffer_pool_full` meanwhile, when large reads fill the node's memory beside the writes. Wait here
too: restart the node only if that line stays once the clients send less.

### The control plane's leader was cut off itself

`status` shows `leader_cut_off`: the leader lost touch with most of the other voters or storage nodes at once, as when
a switch fails over, or its machine stood still. It can't tell which of the silent nodes died, so it keeps their disks
up for 8.5 s more, and the item names them. Nodes that live come back within that time and nothing changes; a dead one
is marked down when it ends. You see the same, for up to 16 s, when more than half of the storage nodes really died.
Wait it out.

If the item says *again and again*, cuts less than a minute apart keep coming back. A dead disk still goes down, once
the leader was in touch for 17 s in all: within half a minute when it is cut off for 2 s of each 6 to 10 s. Writes to
the groups that disk was the primary of wait until then. The item stays until a minute after the last cut, also when no
disk is silent, so the alerts of the chart fire after 5 minutes. Look at the network and the load of the leader's
machine first, then at the nodes named ([why](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/failure-detection.md#a-leader-that-was-cut-off-itself)).

### A group has no leader for longer than a failover

A failover of the control plane or of a metadata group takes a few seconds; meanwhile `status` reads `electing a
leader`. Past 7.5 s it reads `no leader for ...`: for the control plane, mounts pause their writes until a leader
answers; for a metadata group, its files' metadata waits. When a voter's disk is the cause, the same line names it:
`node-11's control-plane voter took 2.4s to make a round durable on its disk file /var/lib/rock-solid/ctl.log`, or
`replica 2 on node-2 took 2.4s to make a round durable on disk 2`; for the control plane the `no-leader` row of
`rock-solid facts` does too. A takeover waits for several such rounds in turn. Look for what loads that disk (another
writer on the same device, a failing drive) and move the load, or the control-plane voter's file, to a quiet disk
([why](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/metastore-raft.md#timing)). With no voter named,
see whether a majority of voters runs and reaches each other.

A slow disk can show before a group loses its leader. A leader takes its disk for hung once a write has waited 1 s,
and steps down; after each write in a row past that, it waits twice as long, up to 4 s. Once a leader's write has
waited half that, the group's `status` line says so: `its leader's round has waited 1.6s on its disk, of the 2s after
which it takes that disk for hung and steps down`, and past it `past its 2s threshold: it has taken that disk for hung
and steps down`. `rock-solid facts` shows each replica's `round_us` and `hung_after_us`.

### A daemon uses more CPU than you expect

Ask it for its CPU profile, taken while the load runs, from any machine with Go that reaches its admin port:

```console
$ go tool pprof -top 'http://10.0.0.1:9400/debug/pprof/profile?seconds=20'
```

It samples only while you ask, 100 times a second per busy thread, and answers one request at a time. Attach the
output to an issue.

### A voter cannot read the control record

`status` lists `voter_cannot_read` and says which of three it is:

- **Another build wrote it.** Run the build it names on that voter.
- **Its copy is damaged.** A voter on the same build reads the record. Stop the voter, move its disk file
  aside and [replace it](nodes.md#replace-a-control-plane-voter) as one whose disk is lost.
- **No voter can read it.** The control plane does nothing until one can: no disk is marked down, and
  mounts pause their writes. Start a voter on the newest build that ever ran here. If that one can't
  either, collect a `rock-solid support-bundle` and [report it](https://github.com/nvcnvn/rock-solid/issues): a
  metadata export doesn't hold this record, so a restore doesn't bring it back.

The voter still votes and stores, so leave it running until you replace it.

### meta replace-voter keeps refusing

`meta replace-voter` is refused while the group's configuration is changing and while a voter removed
earlier awaits its deletion; `status` names what it waits on. A voter removed earlier that went down for good before its
deletion holds the refusal until it is fenced: start it again on an empty disk under its node ID, where it is refused and
fenced, then run the command again.

### A voter swap never finishes

The address given to the new voter is wrong, or it moved. Correct it without a restart:

```console
$ rock-solid meta voter-addr -voter 4=10.0.0.5:7000 -ctl $CTL
```

### The UI says a volume's pool is not known

A volume created by an older build names no pool in its persistent volume, so until a node mounts it the
volumes screen can't tell its pool.

### PVs stay Released after uninstall

On a cluster that no longer serves its metadata (`status` names a metadata group with no leader), the PVs
stay `Released` and their VolumeAttachments are never detached. Remove their finalizers (`kubectl patch
volumeattachment <name> --type=merge -p '{"metadata":{"finalizers":null}}'`, the same for each PV), delete
the PVs, then uninstall.

## Collect a support bundle

```console
$ rock-solid support-bundle --since 2h
```

It writes one `tar.gz` of every node's report, its in-memory trace rings and its flight-recorder files
over the window. Names (hosts, volumes, pods) are replaced by tokens under a key written beside the bundle,
never in it, so the bundle can go into a public issue; keep the key to read the tokens back
(`rock-solid support-bundle token`). `rock-solid status --from <unpacked bundle>` reads the bundle as it
read the cluster.
