READY: #553's fix with its review's F1, F2, F3, F4, F6 and F7 folded into the one commit

The commit under this report is the whole fix, at the top of cloud/base-pool553. No mailbox note was found.

**The cause of #553.** A node told the control plane of a new drive only once its format had begun, so `rock-solid pool` without `-pg-count` could size a
pool, for good, by too few drives. What this session changed is in how the wait for such drives behaves around held drives and new leaders.

## What changed, by finding

- **F1.** `driveHolders` goes through /proc once for all held drives, and `storageNode.nameHolders` runs it beside the loops, never before them. The first
  reports name the drive alone ("which something else holds"); the holder follows by mail to loop 0, and is dropped if the drive was let go of meanwhile
  (`Node.HeldBy`). A stopping node ends the search. 24 held drives on 300 processes of 200 descriptors: 0.10 s, one drive 0.09 s (the review measured 5.5 s for 24).
  The review's test stays, but its limit is no longer a time: 24 drives may take 8 times what one takes on the same machine, where a pass a drive takes about 24 times.
  A second test holds that `newNode` returns with no search made.
- **F2, in, 20 lines, no spec.** `CtlHost.unheard`: a leader names the nodes with a disk in the record that it has not heard from, and sizes no pool until each
  reported or it has led for `node_down_after`. The refusal says "a new leader has yet to hear from node 2". Also when a dead node has a disk in the record, a new pool with no
  `-pg-count` now waits up to 5 s after each change of leader. A node of nothing but lost disks is not waited for. The sentence at line 76 of `docs/design/pools.md` is corrected.
- **F3.** The seven parts are covered: `internal/meta/poolpending_test.go` and `cmd/rock-solid/driveholder_linux_test.go`. The failover that three tests set up is one helper
  now. The review's test for "the device number compared" could not see it: it held /dev/null, a character device, which another check
  turns away. It now holds a second block device, and fails without the comparison.
- **F4.** "which something else holds that this daemon cannot see (a mount or a process of the host, swap, another container, or a killed daemon's last I/O)". The
  troubleshooting page has the same words, says to look on the host itself, and adds `swapon --show`; it also explains the new leader's refusal.
- **F6.** A process name with control characters is printed quoted, by the package's own `printable`; the drive's path too.
- **F7.** A mount point is one word of a shell's command line: as it is, in single quotes, or as `$'...'` for a quote mark or an unprintable character. The test has bash read
  each back. Mount points with a no-break space were also cut short, as the line was split at any white space; it is split at spaces alone now.

## Left out

- F5 and F8, as the brief says.
- Three of the review's green tests that cover no uncovered part: the length of a refusal of 96 nodes, a drive given by two paths, a held drive taken out.

## Checks

4 CPUs, parts side by side. MODEL_GATE_BASE was the base.

| Check | Result |
| --- | --- |
| scripts/lint.sh on the commit | passed |
| internal/meta whole, on the commit | 788 passed, 1 skipped, 108 s |
| internal/ops whole | 248 passed, 1 s |
| internal/node whole, in two halves | 237 passed, 1 skipped (TestFaultCost), 268 s and 381 s |
| cmd/rock-solid whole, on the commit, in two halves | 234 passed, 23 skipped, 184 s and 219 s |
| cmd/rock-solid's tests that need a real mount (RS_FUSE_DIR set) | 20 passed, 469 s |
| the pool and held-drive tests of the daemon under -race, the daemon included | passed |

internal/ops and internal/node ran just before the last changes, which were of tests and of the punctuation of F4's text, in neither package.

**Each rule taken out once** (22 edits, each alone): every one fails a test, after the repair of the device number's test under F3. They are the one pass, no search before
the loops, the search at all, its end with the node, the quoting, the octal digits, the split at spaces, the printable name, the text for the unseen, the device number, the two name filters, the free
drives of the command line, `HeldBy` for a held drive alone, the wait for unheard nodes, its bound, the bound's start at the lead, lost disks in it, the node and `Gone` in `records`, and the
list a follower keeps.

**The daemon on loop devices, `kill -9`, one run each, the last one three:**

| Case | What `pool 1 -preset none` said |
| --- | --- |
| Node killed as the first of two drives opened, started at once | refused, "2 drives of node 2 still being read"; 1.2 s later made, 256 PGs |
| Second drive mounted in another mount namespace, as a pod sees its host's | refused with F4's text; once unmounted the node refused the drive for its ext4, and the pool was made for the one drive, 128 PGs |
| F2: voter and node killed, voter back at once, node 8 s later with a second drive | refused, "a new leader has yet to hear from node 2", then "1 drive of node 2 still being read", then made, 256 PGs |

Two more runs of the last case gave no answer. In one the restarted voter was not up when asked; its log was not kept, so why is not known. In the other my script gave two runs side by side the same port.

## Not checked

- No round, no TLC, no fresh seeds, no conformance traces, as the brief says or does not ask.
- The packages that import internal/meta and internal/node, beyond the four of the brief.
- A real pod in Kubernetes, a real md, device-mapper or btrfs volume (no mkfs.btrfs here, so 2 btrfs tests skip).
- A whole node's start with 24 held drives was not timed from its admin port; that no search runs before the loops is tested, and the search itself is timed.
- F2 with three real voters: in the state machine's tests only.

## Where this meets other branches

None named by the brief.

Tokens: session=7ebc92fe-916c-504f-b225-ecbea4228bd1 fresh=203263 cached=5957219 out=46979
