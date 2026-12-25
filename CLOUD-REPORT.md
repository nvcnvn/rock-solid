LAND

One commit reviewed: 8e0974aee, a new pool waits for every drive its nodes have yet to open (#553). Nothing BLOCKING. Neither costly mistake was found where main
does not have it: no pool was made too small in silence that main sizes right, and every refusal met names the drive or its node and a way on that works. One finding
is worse than main (F1, a slower start with many held drives); it needs a crowded host. No mailbox note was found.

The tests are in the commit below this one: `internal/meta/poolreview_test.go` and `cmd/rock-solid/holderreview_linux_test.go`. Some are red on purpose, so do not land
them as they are; the green ones close gaps (F3) and can.

## Findings

**F1. FOLLOW-UP, worse than main, run. A node with many held drives starts late.** `cmd/rock-solid/node_linux.go:75` looks for the holder of each held drive in turn, each
time through every descriptor in /proc (`driveholder_linux.go:68`), before any loop of the node runs. Until then the node reports nothing, and its disks are marked down
after 5 s. This is no rare state: a killed daemon started again at once found its own drive still held by the kernel (run, loop device), which no process owns, so the
search goes through all of /proc.

| 24 held drives on a host with | main | this commit |
| --- | --- | --- |
| 200 processes of 30 descriptors | 0.72 s | 1.76 s |
| 300 processes of 200 descriptors | 0.56 s | 4.55 s |

Time from the start of the daemon to its first answer on the admin port, one run each, other tests running beside it. Replay:
`go test ./cmd/rock-solid -run TestManyHeldDrivesDoNotHoldUpANodesStart` (24 searches alone: 5.5 s; the test allows 1 s, a limit I chose). Direction: go through /proc once for
all held drives, or after the loops run.

**F2. FOLLOW-UP, as on main, run. A leader that has not heard the nodes of its own disk record sizes a pool by the record alone.** `internal/meta/ctladmin.go:55` asks only
the nodes heard from. With every daemon killed, the voter back at once and the node 8 s later, `pool 1 -preset none` took effect 6.1 s after the restart, by one drive of
two. With the node back at once, or only the voter restarted (3 runs, down 0 or 3 s), it was refused as it should be. `docs/design/pools.md` says that a node not started
or silent is not waited for, but here the leader knows better: the record holds a disk of that node. Its line 76, "a new leader has it at once", is true only of a voter the
reports reached. Replay: `go test ./internal/meta -run TestAPoolIsNotSizedByALeaderThatHasNotHeardTheRecordsNodes` (128 PGs, where 12 drives call for 512). Direction: wait also for a node with
a disk in the record that this leader has not heard, for as long as node_down_after from its lead.

**F3. FOLLOW-UP, run. Parts of the rule that no test covers.** I took 24 parts out one at a time and ran the tests by name that could see it, not each package whole. Of
the 9 that passed, these 7 matter; each now has a test, green at the tip and red with the part out:

| Taken out | Effect | Test now |
| --- | --- | --- |
| the node in `records` (`ctladmin.go:98`) | a new `/dev/sdb` is left out because another node has a disk at `/dev/sdb`: too small in silence | `TestANewDriveIsNotTakenForAnotherNodesDisk` |
| `!d.Gone` in `records` | the drive in a lost disk's place is left out. The comment of `TestADiskOfTheCluster...` claims this case, its body does not have it | `TestADriveInThePlaceOfALostDiskHoldsAPoolBack` |
| the list a follower keeps (`ctlreport.go:32`) | a new leader does not know it until each node's next report | `TestANewLeaderKnowsTheDrivesYetToOpen` |
| drives that nothing holds, in the daemon (`node_linux.go:78`) | the issue itself, back | `TestADaemonsNodeKnowsEachDriveOfItsCommandLine` |
| the device number compared (`openers`) | any process with a /dev file open is named | `TestTheHolderOfARealBlockDevice` |
| the filter by name, block and file (2 parts) | the start hangs on a dead mount | `TestAHungMountDoesNotStopTheSearch` |

The other two are harmless as far as I can read: `settled` in `Node.Opened` (such a disk is in the record), and `Claimed` in `DeviceOutput.Clone` (the text of the holder stays until other news).

**F4. FOLLOW-UP, new text, run. The guess at an unseen holder leads the wrong way.** For a drive in use as swap, and for one mounted in another mount namespace, the message is
"which something else holds that this daemon cannot see: another container's process, or a killed daemon's last I/O". The second is what a storage pod of the chart sees of a drive
its host has mounted, likely the most common wrong drive there: the pod shares neither the host's mounts nor its processes (read; not run in Kubernetes). Say "a mount or a
process of the host, swap, ..." there. By reading, a mounted btrfs is missed too, as mountinfo gives it a device number of its own. Replay: `TestTheHolderOfARealBlockDevice`, parts `swap` and `mount_of_another_namespace`.

**F5. NIT, run.** A process that opened the drive by a name outside /dev, as a container with the host's /dev at /host/dev does, is not found (part `process_that_opened_it_by_another_name`).
**F6. NIT, run.** A holder's process name goes to the node's log and the operator's terminal with its control characters (`driveholder_linux.go:89`, `TestAHoldersNameIsPrintable`).
**F7. NIT, run.** A mount point with a space prints as `a\040b`, which cannot be pasted into `umount` (part `mount`).
**F8. NIT, read.** "1 drive of node 2 still being read" does not say which. For a drive that hangs, "run the command again once they have joined" never comes true; `-pg-count` does work, and the
troubleshooting page says so.

## The questions
1. **Silence.** A leader change, F2 and F3. A drive that fails while read counts as failed and is not waited for, as on main (read). One given by two paths is named as held by the daemon's own process,
   and with one path off the pool is made (run). 100 held drives make a report of 25 KB, where the limit is 16 MiB; 96 nodes of 100 held drives make a refusal of 2.4 KB (run). A late report from before a restart
   could replace the newer one until the next, a second later (read).
2. **Refused for good.** Drive held: named, and freeing it or taking it off works (run, loop device with an ext4 on it). Held drive taken out: failed at once, pool made (run). Node dead: not
   waited for after 5 s (existing test). A cluster's disk given by another path is refused by the record, as on main, and holds nothing back once read (read).
3. **A running cluster.** A known disk that is held, or not read yet after a restart, holds nothing back (run). A new pool now also waits for a disk being added or a new node's held drive: that is the
   design. An existing pool is never refused.
4. **The wire.** Two builds side by side, main's and this one, with a held drive: old leader with new node, new leader with old node, and an old command line. The nodes stayed up, no drive was called
   failed, and pools were made as main makes them; the old command line prints the refusal without "waiting:" (run). FuzzDecodeNodeReport ran 5 minutes, clean. A report is refused only past 16 MiB.
5. **The holder.** No hang on a FUSE mount that answers nothing (run). No process arguments are printed, only its number and name, the drive's path and the mount point. Cost: F1.
6. **The chart's Job** (read). The command exits 1, the pod restarts, 20 times in about 80 minutes, then the Job fails; Helm gives up earlier, at its own timeout. It ends well for a slow drive.
   For a drive that stays held the operator makes the pool by hand with `-pg-count`, as no chart value gives it, and the same command then changes nothing. The page says so.
7. **The tests.** F3.

## Checks
On 8e0974aee, 4 CPUs, parts side by side.

| Check | Result |
| --- | --- |
| internal/node, whole, in two halves | passed. A first run at once was cut by Go's own limit of 10 minutes, with no failure until then |
| internal/meta, internal/ops, cmd/rock-solid, whole | passed, 117 s, 1 s, 455 s |
| Dependents: internal/csi, driver/tcp, frontend/fuse, fsclient, loop/looptest, loop/nettest, tools/fuselayers, tools/recalldata | passed; fsclient 1,386 s |
| internal/chunkstore, whole (its tests import a package that uses internal/meta) | 1,603 s, one failure, below; not of this change |
| FuzzDecodeNodeReport, 5 minutes, one worker | passed |
| `scripts/lint.sh`, MODEL_GATE_BASE at d128f86be | passed, 181 s, without my tests; on those only gofmt and go vet ran |
| The daemon on loop devices, two builds side by side, voter and node killed with `kill -9` | under the questions |

**A failure in the batch under this commit, not of it.** `TestEveryFreedChunkIsInAStoppedDisksList` (internal/chunkstore) fails each time: "0 chunks read zeros and 40 data: the runs prove
nothing". It fails at the base d128f86be too and passes on main (778c309ea). Bisected to c67b35c77 (chunkstore, peerpages: a missing list that waited is not logged behind
the PG's writes): its default seeds no longer reach the case that the test is for. That is no proof of a bug in the store, but the test is red, so it may stop the batch's gate. Replay:
`go test ./internal/chunkstore -run '^TestEveryFreedChunkIsInAStoppedDisksList$'`

## Not checked
- A drive taken out, or one that hangs, during the read of its first 64 MiB: read only, as the read is over in moments here.
- A real md or device-mapper volume, a real btrfs mount, Kubernetes and the chart's Job: no tools for them here.
- An old report that arrives after a newer one, and a rolling upgrade of three voters: read only; the two builds ran with one voter.
- F1's times come from one run each on a shared machine; the effect on a cluster's disks marked down was not measured.
- No random round, no TLC, as the brief says; no pathcost or fault-cost.

Tokens: session=84d1c108-f857-5ace-9b73-57371356ef60 fresh=219780 cached=6528245 out=53469
