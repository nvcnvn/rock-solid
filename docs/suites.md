# The public test suites we run

Well-known test suites that were not written by us, run on a real rock-solid mount. Each has one file, to be read
from top to bottom:

1. It builds rock-solid and starts a cluster on one machine with the operator's own commands: one control-plane voter,
   three storage nodes, three copies of the data, and a mount. Jepsen has five nodes instead, each a container with a
   storage node and a mount, three of them with a voter.
2. It fetches the suite at a pinned commit and builds it.
3. It runs the suite by the suite's own command and exits with its result.

What a file leaves out stands in that file, each with its reason. Nothing else turns a failure into a pass.

| Suite | What it checks | Command | Left out | Last run on `main` |
| --- | --- | --- | --- | --- |
| [pjdfstest](https://github.com/pjd/pjdfstest) `85a8aea9` | POSIX system calls: about 8,800 checks of what each call returns and changes | [`scripts/suites/pjdfstest.sh`](../scripts/suites/pjdfstest.sh) | nothing; 28 checks are marked TODO by the suite itself for every Linux file system | [![suite-pjdfstest](https://github.com/nvcnvn/rock-solid/actions/workflows/suite-pjdfstest.yml/badge.svg?branch=main)](https://github.com/nvcnvn/rock-solid/actions/workflows/suite-pjdfstest.yml?query=branch%3Amain) |
| [Connectathon, cthon04](https://github.com/linux-nfs/cthon04) `86a4501a` | What NFS clients are tested with: basic calls, builds and small programs, special cases, locks | [`scripts/suites/cthon.sh`](../scripts/suites/cthon.sh) | nothing | [![suite-cthon](https://github.com/nvcnvn/rock-solid/actions/workflows/suite-cthon.yml/badge.svg?branch=main)](https://github.com/nvcnvn/rock-solid/actions/workflows/suite-cthon.yml?query=branch%3Amain) |
| [fsx, from xfstests](https://github.com/kdave/xfstests) `d07dca72` | Every byte read back is the byte last written, through random reads, writes, mappings, truncates and hole punches; four at once on two clients, 30 minutes | [`scripts/suites/fsx.sh`](../scripts/suites/fsx.sh) | nothing | [![suite-fsx](https://github.com/nvcnvn/rock-solid/actions/workflows/suite-fsx.yml/badge.svg?branch=main)](https://github.com/nvcnvn/rock-solid/actions/workflows/suite-fsx.yml?query=branch%3Amain) |
| fsx while a disk fails | The same four fsx while the disk that serves their reads fails: one run where it is dead from the second minute on, one where for 10 seconds in every minute one read and one write in 50 gets a wrong byte and the disk reports success. The run counts only if the cluster itself reported the fault | [`scripts/suites/fsx-bad-disk.sh`](../scripts/suites/fsx-bad-disk.sh) | nothing | [![suite-fsx-bad-disk](https://github.com/nvcnvn/rock-solid/actions/workflows/suite-fsx-bad-disk.yml/badge.svg?branch=main)](https://github.com/nvcnvn/rock-solid/actions/workflows/suite-fsx-bad-disk.yml?query=branch%3Amain) |
| [xfstests](https://github.com/kdave/xfstests) `d07dca72` | What Linux's own file systems are tested with: all 809 generic cases, of which 210 pass, 7 are left out and 592 are skipped by xfstests itself ([below](#what-xfstests-skips)) | [`scripts/suites/xfstests.sh`](../scripts/suites/xfstests.sh) | 7 cases, listed in the file: access times (2), `fallocate`'s promise of space (2), lock lists in `/proc`, overlayfs on top of a mount, and unsynced writes in the kernel's cache | [![suite-xfstests](https://github.com/nvcnvn/rock-solid/actions/workflows/suite-xfstests.yml/badge.svg?branch=main)](https://github.com/nvcnvn/rock-solid/actions/workflows/suite-xfstests.yml?query=branch%3Amain) |
| [The Linux Test Project](https://github.com/linux-test-project/ltp) `2279d708` | Linux's own tests of system calls, and of files under load: appends, direct and asynchronous I/O, permissions, bind mounts, locks | [`scripts/suites/ltp.sh`](../scripts/suites/ltp.sh) | listed in the file, each with its reason: tests that never touch the mount, tests that need a block device or an immutable flag, two `renameat2` flags ([#657](https://github.com/nvcnvn/rock-solid/issues/657)), four lock tests ([#658](https://github.com/nvcnvn/rock-solid/issues/658)), and the time of a write to a file still open ([#660](https://github.com/nvcnvn/rock-solid/issues/660)) | [![suite-ltp](https://github.com/nvcnvn/rock-solid/actions/workflows/suite-ltp.yml/badge.svg?branch=main)](https://github.com/nvcnvn/rock-solid/actions/workflows/suite-ltp.yml?query=branch%3Amain) |
| [stress-ng](https://github.com/ColinIanKing/stress-ng) `a1730eb8` | Its file-system class: about 60 stressors, one after another, each checking what it reads back | [`scripts/suites/stress-ng.sh`](../scripts/suites/stress-ng.sh) | nothing; stress-ng itself skips the ones for features a mount lacks | [![suite-stress-ng](https://github.com/nvcnvn/rock-solid/actions/workflows/suite-stress-ng.yml/badge.svg?branch=main)](https://github.com/nvcnvn/rock-solid/actions/workflows/suite-stress-ng.yml?query=branch%3Amain) |
| [Jepsen's local-fs](https://github.com/jepsen-io/local-fs) `0921306e` | Jepsen's test of a file system on one machine: about 100,000 random file operations in ten minutes, each answer compared with a model | [`scripts/suites/jepsen-local-fs.sh`](../scripts/suites/jepsen-local-fs.sh) | losing writes not yet synced, which only its own file system can do | [![suite-jepsen-local-fs](https://github.com/nvcnvn/rock-solid/actions/workflows/suite-jepsen-local-fs.yml/badge.svg?branch=main)](https://github.com/nvcnvn/rock-solid/actions/workflows/suite-jepsen-local-fs.yml?query=branch%3Amain) |
| [Jepsen](https://github.com/jepsen-io/jepsen) 0.3.17 | The test distributed databases are judged by, on five nodes: transactions on shared files under `flock` from every node, while daemons are killed and paused and the network is cut. Its checker, Elle, looks for an acknowledged write that is gone, a stale read, or any result that no one-at-a-time order explains. A second run also drops what a killed node's disks had not synced, as when its power goes | [`scripts/suites/jepsen.sh`](../scripts/suites/jepsen.sh), and [the test](../scripts/suites/jepsen/src/rock_solid.clj) | nothing of Jepsen's; the workload is ours, as it is for every system Jepsen tests | [![suite-jepsen](https://github.com/nvcnvn/rock-solid/actions/workflows/suite-jepsen.yml/badge.svg?branch=main)](https://github.com/nvcnvn/rock-solid/actions/workflows/suite-jepsen.yml?query=branch%3Amain) |

Two more workflows show what those results are worth:

- **The kernel's NFS server** runs the same xfstests cases on the same kind of machine
  ([`scripts/suites/xfstests-nfs.sh`](../scripts/suites/xfstests-nfs.sh)). Only generic/795 is left out, which
  hung there in two of three runs, so NFS's own failures make it red. [![suite-xfstests-nfs](https://github.com/nvcnvn/rock-solid/actions/workflows/suite-xfstests-nfs.yml/badge.svg?branch=main)](https://github.com/nvcnvn/rock-solid/actions/workflows/suite-xfstests-nfs.yml?query=branch%3Amain)
- **A planted bug**: each suite runs on a build whose truncate to a shorter length answers success and
  changes nothing, and must fail
  ([`scripts/suites/planted.sh`](../scripts/suites/planted.sh)). Green here means every suite caught it. [![suite-planted](https://github.com/nvcnvn/rock-solid/actions/workflows/suite-planted.yml/badge.svg?branch=main)](https://github.com/nvcnvn/rock-solid/actions/workflows/suite-planted.yml?query=branch%3Amain)

Jepsen has a check of its own: `scripts/suites/jepsen.sh --no-locks` takes no locks, and must fail with lost updates.

### What xfstests skips

xfstests skips a case when the file system under test lacks what the case needs, and prints the reason. Of the 592:

- 189 need two files that share their blocks (`reflink`, deduplication).
- 102 need a block device, which a network file system does not have.
- The rest need disk quotas, encryption, a forced shutdown, a file system made at a given size, swap files, and
  smaller groups. A few are features we lack: POSIX ACLs, `renameat2`'s flags
  ([#657](https://github.com/nvcnvn/rock-solid/issues/657)), `O_TMPFILE`, and `fallocate` calls that insert or remove a range.

On the kernel's NFS server, on the same kind of machine, xfstests skips 599 of the 809, 202 pass and 7 fail
(generic/020, 221, 258, 309, 486, 634 and 728). generic/795 is left out there: it passed in one run and hung in two. Of our
7, NFS passes 213, 504, 701 and 798 and skips the other three.

rock-solid mounts with `nosuid` and `nodev`. The file lifts both for this suite, whose cases expect Linux's defaults,
except where a case asks for them.

**Reading a badge.** It is GitHub's own, for the newest finished run on `main`; a click lists the runs. Green means the
suite exited with success.

**Run one yourself.** On a Linux 6.12 or later machine with root, run the command from the repository's root; the head of
the file names the packages it needs. It installs `/usr/local/bin/rock-solid` and works in `/var/lib/rs-suite`. On GitHub,
start the suite's workflow by hand.

**What this does not show.** One machine holds the whole cluster. Only Jepsen kills, pauses and cuts off nodes, and
only Jepsen has several clients write one file, always under a lock. Only fsx has a disk that fails, one of the three.
Writers without locks are the work of [our other tests](design/testing.md). Jepsen's power cuts drop what a disk was
not asked to sync; a real drive may also tear a write in two. Jepsen's authors have not reviewed our test.
