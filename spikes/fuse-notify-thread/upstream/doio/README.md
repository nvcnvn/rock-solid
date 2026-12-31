# LTP's iogen01 on a rock-solid mount

**Question.** LTP's `iogen01` wrote 126,508 bytes under an `fcntl` lock of those bytes, `O_SYNC`, and read back older
bytes from the first page boundary on, with one mount and no fault (issue #664). Is the store wrong or the page, and why?

**Answer.** The page. It is the [fill window](../../../../docs/design/fill-window.md), entered through another process's
readahead: the kernel reads ahead without looking at locks.

## Files

- `iogenlike.c`: the load in one file: processes take turns in sequential requests of 1 byte to 128 KiB, each under a
  lock of its bytes, written by an `O_SYNC` handle and read back by another. At an old read-back it reads the range
  again, with `O_DIRECT`, after 0.1 s and with the page dropped. Its head comment names the options.
- `up.sh`, `down.sh`: a cluster of three storage nodes on one machine and a mount. `many.sh`: copies of the load at
  once. `cmp.sh`: the same loads on several builds, each `/oldread/rs-<name>`; it expects this directory at `/oldread`.
- `trace.bt`, `around.py`: a bpftrace script of the page fills, requests, page drops and attribute answers, and the
  events around a hit.

The disks lie in `/dev/shm`, 2 GiB each: on a slow disk the load makes 60 writes a second and meets nothing.

## A hit

Linux 7.0.0-48 (arm64), ddc098363, two processes, 2026-12-31. A writes 170600 to 270895 (pages 41 to 66), B works in
the file's bytes before it. Times in µs from the start of A's `write()`:

| Time | Process | Event |
| --- | --- | --- |
| -1,353 | B | `FSYNC` of its own last write, which commits a new `mtime` |
| 1,047 | A | begins to fill pages: 41 is filled and unlocked, a later one is locked by a `READ` in flight |
| 3,237 | B | takes an attribute answer with that `mtime`: the kernel drops the file's pages, 41 among them |
| 3,299 | B | reads page 41, which holds the last bytes before A's; the answer has A's bytes as they were |
| 4,648 | A | sends its `WRITE` |
| 6,775 | A | reads back: `GETATTR`, whose answer has a newer `mtime`, as the daemon saw the `READ` before the `WRITE` |
| 6,902 | B | a `WRITE` of its own ends |
| 7,240 | A | the kernel discards A's answer, as B's `WRITE` ended meanwhile, and A reads page 41 from the cache: old |

`O_DIRECT` and the next cached read returned A's bytes. A hit traced on x86 (7.0.0-1024-azure) has the same order.

## Rates

Read-backs that returned old bytes over all read-backs, each build in six jobs on GitHub's hosted runners (Linux 7.0,
x86, 4 vCPUs), 140 s per load and job, 2026-12-31. "Without" is mtime660's 86c8f2f30, "with" adds the rule that
[the node's own commits drop no page](../../../../docs/design/fill-window.md#the-nodes-own-commits-drop-no-page).

| Load | Without | With | Writes, with over without |
| --- | --- | --- | --- |
| 4 copies of 2 processes on two files (`4 -p 2`) | 4 / 906,078 | 0 / 1,247,761 | 1.38 |
| the same, each file opened and `stat`ed every second (`-o 1000`) | 7 / 904,566 | 0 / 1,229,886 | 1.36 |
| 2 copies of 4 processes on two files of 512 KiB (`2 -p 4 -K 512`) | 75 / 930,526 | 0 / 1,404,547 | 1.51 |
| the same with `-o 1000` | 66 / 936,919 | 4 / 1,382,522 | 1.48 |

The stored bytes were right at each hit. In each job the build with the rule ran first, so the last column is rough.

Without locks, two processes writing alternate 20 KB records of one file with a `stat` each second (`-N -S -a 1000`,
rs-test, arm64): 0 / 694,873 on ddc098363 and 0 / 745,701 on 23d6713f6.
With every file opened direct (ddc098363, a test build, 25 s per load): 0 / 22,584, too few to tell a rate.

Not tested: two nodes, mapped readers.
