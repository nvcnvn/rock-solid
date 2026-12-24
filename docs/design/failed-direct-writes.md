# Failed direct writes

When an `O_DIRECT` call past the size the kernel holds fails, the kernel truncates the file to that size, to take back what a part of the call may have added (`fuse_direct_IO`, `fuse_do_truncate`, Linux 5.15 to 7.3), and drops the answer. It does so even when it failed the call before it sent a `WRITE`, as for a bad buffer. Since Linux 6.13 it does the same after a failed call without `O_DIRECT` by io_uring or `libaio` through a handle the daemon opened for direct I/O (`fuse_direct_write_iter`), as it opens one while the file has a [loss](lost-writes.md#lost-writes) to report; a synced write that reports the loss is a failed call to the kernel. No truncate follows a `pwrite` through that handle, or any such call before Linux 6.13, but they look the same, so the daemon takes each failed write through such a handle for one the kernel may undo.

Three things make this truncate dangerous on a shared file:

- **The size can be old.** The kernel fetches none first, so another node may have committed bytes past it.
- **A truncate reaches every node.** Its [drain](freeing-space.md#freeing-space) ends the claim of each node on what it wrote past the new size and has not synced, with no error, as it should for a program's.
- **It looks like a program's.** The `SETATTR` is the one `ftruncate` sends, field for field.

## Who sent it

The thread that sent the `SETATTR` still waits in its system call, so the daemon reads which one that is from `/proc/<pid>/syscall`, for a `SETATTR` of the size through a handle. It took 28 µs in the median and 1.4 ms at most with every CPU busy (Linux 7.0), beside a truncate's metadata commit. The frontend reads it and hands the state machine the answer, as it does an opener's credentials.

| The thread is in | Whose truncate | What it does |
| --- | --- | --- |
| `ftruncate` (a 32-bit program's too) | the program's | cuts as asked |
| `write`, `pwrite64`, `writev`, `pwritev`, `pwritev2`, `io_submit`, `sendfile`, `splice`, `copy_file_range` | the kernel's | [lowers this node's own size](#what-the-kernels-truncate-does) |
| anything else, or not readable | can't be told | cuts as asked, or `EIO` ([below](#a-caller-that-cant-be-told)) |

The number is the current call's: the kernel sets it at the call's entry, and the thread sleeps in the kernel until the daemon answers, which neither a stop, a tracer nor a kill ends once the daemon has read the request. A call the kernel restarts under a number of its own (`restart_syscall`) counts as unknown.

## What the kernel's truncate does

It takes back the node's own idea of the file's size, and sends nothing. The truncate names the size the kernel held as the call failed. All the node acknowledged before the call lies under that size, or as far past it as the daemon moved the node's last append to the file's end ([Locks](cache-coherence.md#locks)). So what the node shows past the committed size goes down to there. The answer carries the size the daemon then holds, and with no timeout, so the node's next stat, read past the end or append asks again.

**What the failed call stored stays in its chunks.** Past the end nobody reads it, and a later write that leaves a gap over it finds it and has the file settled, as after a client that died ([Freeing space](freeing-space.md#freeing-space)). It can be read, at its place in the file, in these cases:

- The end lies past it: another node had written further before the call. One machine gives the same, as the call then extends nothing.
- It was committed before the truncate, by an `fsync` or close of another process of the node, or by an `O_DSYNC` call part by part, where a part that failed before one that landed leaves zeros, or what a client that died had written there and never committed (#409).
- The call was long enough to raise `alloc_end` twice. A raise in the middle of a direct call commits only what the node had written by the raise before it, so one raise commits no part of the call. It can't commit nothing: other nodes would not count a growing file in the [volume's size](capacity.md#a-filesystem-volumes-size-is-a-quota) until its `fsync`.
- The kernel had heard a larger size, by a stat during the call or since the node's last moved append.
- The daemon restarted before the truncate.
- The caller [can't be told](#a-caller-that-cant-be-told), so the undoing gets `EIO`: the part that landed and its size stay, also in a file one node alone writes.
- A later call over the same range fails too, and its size is committed or its caller can't be told: where that call's own part did not land, an earlier undone call's bytes show. A `WRITE` counts the rest of its call in flight as written, so it does not look there.
- Another node's write looked at its gap while the failed call ran: the settle spares what lies below the mark of the node whose call it was, which the undoing then lowers.

A call that failed promises nothing about its own range. Nothing acknowledged goes, on this node or another.

## A caller that can't be told

An io_uring's write and truncate both show `io_uring_enter`, or in a worker of its own a program counter of 0 and an older call's number. A 32-bit program's write has a number of another table. A thread outside the mount's PID namespace arrives as PID 0. And the read can be [refused](#the-right-to-read-it).

Such a truncate fails with `EIO` if its handle is `O_DIRECT` or was opened for direct I/O, and it would cut the file, and either cut bytes the kernel was not told of, or follow a failed direct write of the file, or was resent after a restart. A program can turn `O_DIRECT` on or off after its open, so the daemon goes by the open flags of the handle's last `WRITE`, refused ones included, but not a mapped page's (`FUSE_WRITE_CACHE`): the kernel writes one back through any handle that can write, with no open flags, and undoes none that fails. A daemon that takes over learns the handle's flag and the failed write from the [marks of the state](kept-buffers.md#which-entries-count); one whose predecessor wrote none knows a handle as `O_DIRECT` from its next write on. The kernel drops that answer to its own; a program reads the file's size, which tells the kernel, and asks again. Otherwise it cuts as asked, since refusing more would stop programs that did nothing wrong. That leaves one loss, whose steps are in [Guarantees](../operator/concepts/guarantees.md#what-does-not-yet).

## The right to read it

`/proc/<pid>/syscall` takes the right to attach to the thread as a debugger does (`PTRACE_MODE_ATTACH_FSCREDS`). The daemon finds out at the first truncate it has to ask about, and says a refusal, or a program that arrives as PID 0, in its log once and in the mount's `callers` fact. No process stands in for the others: process 1 of a container can hold a capability the daemon lacks, and is then refused while every other process can be read.

| Where | The read |
| --- | --- |
| Root on a host, `ptrace_scope` 0 to 2 | works, by `CAP_SYS_PTRACE` |
| `ptrace_scope` 3 | refused to root too, until a reboot |
| The chart's CSI mounter | works: privileged, so with every capability and no seccomp filter, and in the host's PID namespace, so it sees the threads of every pod |
| A program in a pod with a user namespace of its own | works: the mounter's capability is of the host's user namespace, which holds the pod's |
| A program confined by AppArmor or SELinux | should work, by their sources: a privileged pod is itself unconfined (`spc_t`). SELinux's `deny_ptrace` refuses it. Not tested |
| A daemon in a PID namespace of its own | works for the threads in it; one outside arrives as PID 0 |
| A daemon without root | does not arise: it can't mount |

## Rejected

- **A truncate down to what others committed**: it cuts the failed call's committed parts too, but takes what another node wrote and has not synced, and that node's `fsync` answers 0 (#488). Only the other node knows of those bytes. Sending it while the node holds the file's write lock, or as a settle whose drain cuts nobody, would clean up more; the second is a new protocol step.
- **Clearing the failed call's range**: another node may have written there since.
- **A mark that a failed `WRITE` leaves on its handle**: no `WRITE` is seen of a call the kernel failed by itself, and a process killed in its call sends no truncate, so the mark takes the next program's `ftruncate` for it. It would also be one more thing in the mount's saved state.
- **Telling the two apart by the size named**: the kernel can drop an attribute answer unseen (`attr_version`), so the daemon never knows which size it holds.
- **Refusing every truncate that may be the kernel's**: `EIO` renews no size in the kernel, nor does `FUSE_NOTIFY_INVAL_INODE`, so a program's retry would fail for good.
