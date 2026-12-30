# The public test suites we run

Well-known test suites that were not written by us, run on a real rock-solid mount. Each has one file, to be read
from top to bottom:

1. It builds rock-solid and starts a cluster on one machine with the operator's own commands: one control-plane voter,
   three storage nodes, three copies of the data, and a mount.
2. It fetches the suite at a pinned commit and builds it.
3. It runs the suite by the suite's own command and exits with its result.

What a file leaves out stands in that file, each with its reason. Nothing else turns a failure into a pass.

| Suite | What it checks | Command | Left out | Last run |
| --- | --- | --- | --- | --- |
| [pjdfstest](https://github.com/pjd/pjdfstest) `85a8aea9` | POSIX system calls: about 8,800 checks of what each call returns and changes | [`scripts/suites/pjdfstest.sh`](../scripts/suites/pjdfstest.sh) | nothing; 28 checks are marked TODO by the suite itself for every Linux file system | [2026-12-30, passed](https://github.com/nvcnvn/rock-solid/actions/runs/52775612072) |
| [Connectathon, cthon04](https://github.com/linux-nfs/cthon04) `86a4501a` | What NFS clients are tested with: basic calls, builds and small programs, special cases, locks | [`scripts/suites/cthon.sh`](../scripts/suites/cthon.sh) | the long form of the basic part, which ran with fewer files and directories; the other three have one form | [2026-12-30, passed](https://github.com/nvcnvn/rock-solid/actions/runs/52776208512) |
| [fsx, from xfstests](https://github.com/kdave/xfstests) `d07dca72` | Every byte read back is the byte last written, through random reads, writes, mappings, truncates and hole punches; four at once on two clients, 30 minutes | [`scripts/suites/fsx.sh`](../scripts/suites/fsx.sh) | nothing | [2026-12-30, passed](https://github.com/nvcnvn/rock-solid/actions/runs/52776223369) |

**Run one yourself.** On a Linux 6.12 or later machine with root, run the command from the repository's root; the head of
the file names the packages it needs. It installs `/usr/local/bin/rock-solid` and works in `/var/lib/rs-suite`. On GitHub,
start the [suites workflow](../.github/workflows/suites.yml) by hand; a job is green only if its suite exited with success.

**What this does not show.** One machine holds the whole cluster, and nothing fails while a suite runs: crashes, cut
networks and bad disks are the work of [our other tests](design/testing.md). The suites run in three copies, but no two
clients write one file at the same time.

**Still to come:** the same files against the kernel's NFS server, a run on a build with a planted bug that must fail,
xfstests in full, the Linux Test Project's file-system tests, and Jepsen.
