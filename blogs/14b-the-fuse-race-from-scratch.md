# The FUSE race, from scratch

[Post 14](14-a-fuse-race-found-by-simulation.md) tells how rock-solid's tests found a race in the
Linux kernel, and it is written for people who know the kernel's file code. This post is the same
bug for everyone else: a backend or DevOps engineer who has used files all their life and never
looked under them. It goes in two levels. The first tells the story with no kernel words at all. The
second puts the real names on it and says why each piece is there. Read the first, and stop there if
it is enough.

## Level 1: the story, with no kernel words

Picture an office. Programs are the staff. They never fetch files themselves: they ask the **front
desk**. The real files live in a back room, looked after by a **clerk**, and only the front desk talks
to the clerk. Walking to the back room is slow, so the front desk keeps **photocopies** of the pages
people asked for in a tray, and hands those out when it can.

The front desk follows four rules:

1. **Reading.** If the tray has a copy of the page, hand it over. If not, ask the clerk, put the
   answer in the tray, and hand it over.
2. **Writing.** Update the copy in the tray first, then send the change to the clerk. Tell the writer
   "done" only once the clerk has it.
3. **Emptying the tray.** When someone opens a file and the clerk says "this file changed, don't trust
   your copies", throw away every copy of that file.
4. **Checking.** Before handing out a copy, ask the clerk "has this file changed?". If yes, throw the
   copy away and fetch a fresh one.

Each rule is sensible. Here is how they go wrong together. A writer changes pages A and B of a file:

1. The front desk updates its copy of page A. Page B is busy (someone else is fetching it), so the
   change waits: the clerk has not been sent anything yet.
2. Someone opens the file. The clerk says "don't trust your copies", and the front desk empties the
   tray, **including the new page A**.
3. A reader asks for page A. The tray has nothing, so the front desk asks the clerk, who still has
   the old page A, since the write has not reached the back room. The old page A goes into the tray. Nothing is
   wrong yet: the write has not finished.
4. Page B frees up, the change reaches the clerk, and the writer hears "done".
5. The reader asks for page A again. The front desk checks with the clerk, who says "yes, it changed".
   But while that question was out, the writer finished *another* change, and the front desk has one
   more rule: **an answer that may be older than a change I just finished is not to be trusted, so
   ignore it**. It ignores the "yes" and hands out the old page A.

The reader started after the writer heard "done", and still got the old page. That breaks a promise
every program relies on without thinking: once a write is done, a later read sees it.

The last rule is not a mistake on its own. Without it, an old answer could undo a newer change, such
as a file growing. Here it happens to throw away the one warning that would have fixed the tray.

**Who can hit it.** Two programs on the same machine, touching the same bytes of the same file at the
same moment, with nothing coordinating them. Most software never does that: one program writes a file
and others read it later, or they take a lock first, as databases do. A read on another
machine is not affected, nor a read after the writer closed the file or flushed it (`fsync`).

**The fix, in one sentence.** Once the clerk has a write, if any of its pages was thrown out of the
tray in the meantime, throw those pages out again, so the next reader fetches the new ones. The front
desk already does exactly this for one other kind of write; the patch does it for this one too.

## Level 2: the real names

| In the office | In Linux |
| --- | --- |
| Staff asking the front desk | Programs making **system calls**: `open()`, `read()`, `write()` |
| The front desk | The **kernel**, the core of the operating system; every file call goes through it |
| The tray of photocopies | The **page cache**: file data kept in memory, in 4 KiB **pages** |
| The clerk in the back room | The **FUSE daemon**: an ordinary program that serves the files. rock-solid's client is one |
| Asking the clerk | A **request** the kernel sends the daemon through `/dev/fuse`: `READ`, `WRITE`, `OPEN`, `GETATTR` |
| "Don't trust your copies" at open | An answer to `OPEN` without the **`keep_cache`** flag |
| "Has this file changed?" | A `GETATTR` (get attributes) answer with a new modification time, **`mtime`**, under the `auto_inval_data` option |
| "Ignore an answer older than my change" | The **`attr_version`** check: the kernel discards an attribute answer when the file changed locally while it was out |
| Page B busy | Page B **locked** by another read in progress |
| Update the copy first, send it after | **Write-through** mode: copy into the page cache, then send the `WRITE` |

Why each piece is there:

- **Why a cache at all.** Memory answers in nanoseconds; the daemon, which may reach storage over the
  network, in microseconds to milliseconds. The page cache is why a second read of a file is fast.
- **Why FUSE.** FUSE (filesystem in userspace) lets a filesystem be a normal program instead of kernel
  code: no kernel module to build per distribution, and a bug crashes a process, not the machine. That is why rock-solid's client is a FUSE daemon ([post 09](09-rwx-filesystem-and-cache-coherence.md)).
- **Why the daemon empties the cache at open.** Files change on other machines too, and this machine's
  kernel cannot know. So at each open the daemon checks whether the file changed elsewhere, and if so
  answers without `keep_cache`, and the kernel drops its old copies. This is close-to-open consistency,
  the same promise NFS makes ([post 09](09-rwx-filesystem-and-cache-coherence.md)).
- **Why the copy is unlocked before it is sent.** A write copies from the program's memory, and that
  memory may not be loaded yet (a **page fault**). Loading it while holding the page's lock could make
  the kernel wait on itself forever, a **deadlock**, so since 2021 the kernel unlocks each filled page
  before it sends the `WRITE`. That unlock opens the window of step 1.
- **Why the kernel ignores some answers.** A `GETATTR` answer describes the file when the daemon
  wrote it. If a local write finished in between, the answer may be older than what the kernel knows,
  and applying it could, for one, shrink the file back to its old size. Discarding it is right in
  general; in this race it discards the warning.

[Post 14's diagram](14-a-fuse-race-found-by-simulation.md#the-race-step-by-step) draws the five steps
with these names, and names the kernel functions behind each one.

## Fixes that were turned down

Each of these closes some or all of the window; each was turned down for what it costs.

- **Keep the copy locked until the clerk has it** (the 2025 report's patch). The front desk would hold
  page A until the write reaches the clerk, so nobody could throw it away. This brings back the 2021
  deadlock: a writer whose memory has to be loaded waits on itself.
- **Don't treat your own changes as "changed"** (the FUSE maintainer's first sketch). The `mtime` the
  writer's own write produced would no longer empty the tray. It covers only the checking route:
  an open answered without `keep_cache` still empties the tray in the window.
- **Make tray-emptying wait for writes in flight** (the maintainer's test patch). The desk would empty
  the tray only after the clerk has every write it is carrying. It works, but every open and every
  check then waits on writes; in the patch's measurements readers made up to 90% fewer reads.
- **Let the clerk throw the pages out**, rock-solid's own option: before saying "done", the
  daemon tells the kernel to drop the pages that were read back (`FUSE_NOTIFY_INVAL_INODE`). The drop
  waits on locked pages, and some are locked by requests only the daemon can answer, so it needs a
  helper thread of its own, must leave out the write's last partly filled page, which the kernel keeps
  locked until the answer, and needs three rules that each prevent a hang. A tiny window stays even then.
  Two extra threads and that many ways to hang cost more than a case this rare
  ([the fill window](../docs/design/fill-window.md#what-tier-1-leaves-open)).

The chosen fix, emptying that part of the tray again once the clerk has the write, makes no reader
wait and costs nothing unless the race actually happened.

## How a simulator found it

rock-solid's tests do not run a real kernel. They run the real client daemon against a Go program
that plays the kernel's side of FUSE, written rule by rule from the kernel's source. Everything in a
run, the order in which threads go, network delays, crashes, is chosen by a random-number generator
started from one number, the **seed**. The same seed replays the same run exactly, so any failure
comes with its own replay button. Thousands of seeds run every day, and each run checks every read
against the writes that finished before it ([post 12](12-testing-for-trust.md)).

One seed caught a read returning old bytes over a finished write. The simulator could have been wrong
about Linux, so a small test program staged the same five steps on a real Linux 7.0 machine
([the spike](../spikes/fuse-notify-thread/README.md)), and the real kernel did the same. A search of
the kernel mailing list then found the race reported in October 2025, discussed, and still unfixed.

## What it means for rock-solid

rock-solid's daemon cannot close the window cheaply (the last fix above), so the race is written down as a limit in the operator guide's
[guarantees](../docs/operator/concepts/guarantees.md): two processes on one node writing and reading
the same bytes at once, with no lock, can see old data. Locks (`flock`, `fcntl`, SQLite's), reading
after the writer's `close` or `fsync`, and reads on other nodes are not affected. The fix belongs in
the kernel, where it fixes every FUSE filesystem at once, and a patch is being prepared.

## Further reading

- [Post 14](14-a-fuse-race-found-by-simulation.md): the full story, with the kernel code, the failing
  seed and the mailing-list thread.
- [The study](../studies/fuse-same-node-coherence/README.md): how other FUSE filesystems live with it.
- [The spike](../spikes/fuse-notify-thread/README.md): the real-kernel reproduction and measurements.
- [The fill window](../docs/design/fill-window.md): rock-solid's design decision.
