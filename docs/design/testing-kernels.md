# Simulated kernels

The simulated mount (`sim.Mount`, [Testing strategy](testing.md#simulated-fuse-clients-and-kernel-transcripts)) was written from one release's `fs/fuse`, so a daemon that relies on a rule another release changed, or on an order Linux happens to keep, passes every run. Two personalities close that gap: each mount plays a Linux release (`sim.Kernel`), and a quarter of the seeds add the adversary, which takes the liberties the FUSE protocol and the VFS allow and Linux takes only rarely.

A kernel is a release number, not a set of feature flags: each rule that differs among the releases branches on `since(mainline, stable backports...)` with the commit that changed it, so a stable line that took a fix by backport (6.12.64 took `b359af8275a9` from 6.19) answers by its point release. A flag set per behaviour was rejected: it can describe kernels that never existed, and the next rule would need every release's flag set again. Every rule not in the table is the same in all the releases modelled, checked function by function against each release's source: `fuse_reverse_inval_inode`, the attribute-change rules, `keep_cache` at open, `fuse_fill_write_pages`, flush and release.

## Releases

Every fsclient run draws its kernel per seed from its own source (`seed` mixed with a constant), so the run's own random sequence, which the pinned seeds rely on, is unchanged by the draw. The supported releases, from the operator guide's minimum of 6.12, are each line's last stable release: 7.3.8, 6.18.67 and 6.12.121, and 6.12.0, kept because it lacks the drop after a direct write that 6.12.64 took by backport, as an unpatched node runs it.

| Behaviour the daemon sees | Changed by | Releases that have it |
| --- | --- | --- |
| `INIT` minor | `fuse.h` | 34 (5.15), 37 (6.1, RHEL 9), 39 (6.6), 41 (6.12), 45 (6.18), 46 (7.3) |
| 64-byte `INIT` with `FUSE_INIT_EXT`; before, 16 bytes and no high flags | `53db28933e95`, 5.17 | all but 5.15 |
| `FUSE_HAS_RESEND` offered, `FUSE_NOTIFY_RESEND` taken (else `EINVAL`) | `760eac73f9f6`, 6.9 | 6.12 and later |
| `FUSE_REQUEST_TIMEOUT` offered | `0f6439f61a6e`, 6.15 | 6.18, 7.3 |
| A direct write drops the cached pages it writes over before its `WRITE`s | `80e4f25262f9`, 6.6 | 6.6 and later |
| ... and again after them, if any byte was written | `b359af8275a9`, 6.19; stable 6.18.3, 6.12.64, 6.6.120 | all but 6.12.0 and the lines below 6.6 |
| ... after them only the pages written, `O_DIRECT` too | `2b0408d0284f`, 7.2 | 7.3 |
| A failed or short cached `WRITE` leaves its filled pages uptodate, the refused bytes readable on that mount | `1a061c554253`, 7.3 | 7.3 |
| A short `READ` cuts the size when the node's attributes did not change since it was sent; before, only when no attribute of the mount changed | `484ce65715b0`, 5.16; stable 5.15.109 | all but RHEL 9 |
| A write that wrote nothing still moves the attribute version | `d347739a0e76`, 5.16 | all but 5.15 and RHEL 9 |
| `copy_file_range` sends `COPY_FILE_RANGE_64`, then `COPY_FILE_RANGE` on `ENOSYS` | `7a37f55af7af`, 6.18 | 6.18, 7.3 |

Not modelled: `sendfile` and `splice`, which read the page cache with no attribute fetch ([`sendfile` and `splice`](fill-window.md#sendfile-and-splice)), `READDIRPLUS`, FUSE over io_uring (offered only with the `enable_uring` parameter, and the daemon refuses it), large folios (`b46e09667411`, 7.4-rc) and the async direct read's attribute version (`fc60668db855`, 7.4-rc), `FORGET` (the model sends none, and `OpenInode` takes a held inode as pinned), and interrupts of any request but `SETLKW`.

## Older lines

The long-term lines below the minimum that Kubernetes nodes still run are modelled for exploration, with no claim of support: 6.6.164, 6.1.194, 5.15.227 and RHEL 9, CentOS Stream 9's 5.14 whose `fs/fuse` took backports up to FUSE 7.37 but not `484ce65715b0` or `d347739a0e76`, so the rules see it as 5.14. A run draws one of them a third of the time, and only in a sweep's or fresh range's seeds (`seeds.Swept`), never the gate's. A failure only they show is triaged: a behaviour the FUSE protocol allows is a daemon bug, fixed like any other; the old kernel's own bug or missing feature is a finding here, not fixed.

- No release below 6.9 takes `FUSE_NOTIFY_RESEND`, so a restarted daemon cannot adopt the mount's requests: on 6.6, 6.1, 5.15 and RHEL 9 a daemon restart means a remount, and the runs turn adoption off there.

## The adversarial kernel

`Mount.Adversary` gives a mount a random source from which it takes these liberties, each legal by the rule named:

- **Any waiting request next.** Requests waiting together come from different processes, a process waiting on its own, or a `RELEASE` held behind `max_background` (`fuse_request_send_background`, `dev.c`); any of them could have been queued first, as a process may be preempted after its last step and before it queues. An `INTERRUPT` goes before every request, and resent requests before the rest (`fuse_dev_do_read`, `fuse_resend`). Limiting the reorder to different inodes was rejected: two processes on one file race the same way.
- **A clean page dropped.** Before a read of the device, any page no request holds, as reclaim does (`shrink_folio_list`, `mm/vmscan.c`); without `writeback_cache` every page is clean, and a mapped one is unmapped first. A `READ` holds its pages locked, and a cached `WRITE` references the pages it filled until its reply (`fuse_send_write_pages`), which reclaim (`__remove_mapping`) and `drop_caches` (`mapping_evict_folio`) skip, so neither leaves the cache while it is out.
- **Attributes made stale**, as another process's `statx` with `AT_STATX_FORCE_SYNC` does (`fuse_update_get_attr`, `dir.c`).
- **Names forgotten** whose nodes no file holds open, as the dcache shrinker does, so the next open looks the name up again; an open file pins its dentry.
- **A `SETLKW` the daemon read interrupted**, as a signal does (`request_wait_answer`); an `EINTR` answer restarts the lock as a new request (`fuse_setlk` returns `ERESTARTSYS`, restarted under `SA_RESTART`).
- **Readahead.** A cached read's `READ` takes up to `max_pages` missing pages, stopping at a cached page and at the size (`fuse_readahead`, `file.c`).
- **Short pieces.** A cached `WRITE` may end at a page short of what it could carry, as a fault in the process's buffer ends `fuse_fill_write_pages`, and a direct request at a page, as a buffer across more pages bounds `fuse_get_user_pages`.

A failure under the adversary is a daemon bug only if the liberty is legal; else the personality is fixed.

Its plant is issue #126's bug: a daemon serving a `READ` without waiting for the `WRITE`s of its bytes sent before it (`readPastWrite`) caches the old bytes over an acknowledged write once a page the write filled leaves the cache before its `WRITE` lands. Reclaim cannot drop that page, but `invalidate_inode_pages2` does, and this daemon's own answers call it: an `OPEN` answered without `keep_cache`, a new `mtime` under `auto_inval_data`, `NOTIFY_INVAL_INODE`. The fsclient runs reach the plant at about one seed in 100, with the adversary or Linux's usual order, so `TestTheAdversaryCatchesAReadPastAWrite` scripts it: a file whose new `mtime` the kernel has not asked for, a `WRITE` out, and a read of its page beside it. Linux serves the page from its cache; the adversary, letting the attributes go stale, drops it in a fifth of its draws, and a later read returns the old bytes. Issue #193, a lost write read back through its handle from pages another handle's `READ` cached, is a bug only the adversary's readahead has reached.
