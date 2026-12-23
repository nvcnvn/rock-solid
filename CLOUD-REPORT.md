# Review: ba80e2822, the mount runs fill small disks in one seed of three

**Verdict: FIX.** No product bug and no false failure was found. The excuse accepts refusals no full disk made, and a seed that fills a
disk nearly stops writing, so it tests less than the same seed did before. Both are in the harness.

The view below was formed before reading the author's report. "Full-disk seeds" are the seeds that draw a small disk: 17 of seeds 0 to
59, 9 of 0 to 29. "Ran" means I ran it, "read" that I only read the code.

## Findings

### 1. BLOCKING: the excuse never asks whether the disk was full, or whether the write added data (ran)

`internal/fsclient/rundisks_test.go:221` (`heardFull`) takes any `NoSpace` from a disk drawn small. It checks neither that the disk is
at its `write_limit` nor that the bytes needed room. `docs/design/capacity.md` promises that only writes that add data are refused, and
only at the limit. Two plants in `Replica.clientUpdate` (`internal/chunkstore/replica.go`) pass every seed:

| Plant | Seeds where it acted | Caught |
| --- | --- | --- |
| `refuseEarlySmall`: a small disk *below* its limit answers one write in 8 `NoSpace` | 14 writing through (275 refusals), 12 writing back (39), 15 copying (300) | 0 |
| `refuseOver`: a full disk refuses overwrites too (the `!r.st.Overwrites(…)` term dropped) | 8 writing back (239 overwrites refused) | 0 |

The same early refusal from disks of any size (`refuseEarly`) is caught in 5 of 5 big-disk seeds, so the hole is only the excuse.

Repro, before the `switch` of `clientUpdate`, then the four runs:

    if u.Kind == KindWrite && !u.Granted && e != nil && i >= 0 && u.ID%8 == 3 && u.Session < 1<<62 &&
        r.disk(r.cfg.Disk).blocks < 1<<18 && !r.full(ctx, u.PG.PG, p, e) {
        r.reply(ctx, ev.Peer, u.ID, Response{Status: StatusNoSpace}, out)
        freeBuf(ctx, ev.Msg.Buf)
        return
    }

Suggested fix, tried: in `devRep.onEvent`, before the device takes an ungranted write, note its client and ID if
`Store().Fill()+512 >= blocks/5` and `!Store().Overwrites(…)`; `heardFull` excuses only a noted ID. The 512 blocks allow for the
primary's 100 ms fill sum. Over the full-disk seeds of 0 to 29 it catches `refuseEarlySmall` in 7 of 9 writing through and 4 of 9 writing
back, and `refuseOver` in 3 and 2 of 9. With no plant, 51 runs (17 seeds; through, back, copying) had no false failure. Add both plants to
`TestPlantedFullDiskBugsFailTheMountsRun`.

### 2. BLOCKING: once a disk is full the run hardly writes, and older bugs hide there (ran)

`rundisks_test.go:23-27` and `:175` (filler) and `:270-272` (writer). Writes that succeeded in a whole run:

| Seed | 2 | 3 | 7 | 10 | 14 | 17 | 19 | 24 | 25 |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| Through, small disks | 164 | 1622 | 1163 | 1105 | 14 | 36 | 193 | 193 | 259 |
| Through, big disks | 1734 | 1881 | 2040 | 1332 | 1750 | 1684 | 2000 | 2109 | 2040 |
| Back, small disks | 99 | 1719 | 1644 | 1272 | 135 | 16 | 1152 | 949 | 1517 |
| Back, big disks | 1896 | 2291 | 1937 | 1894 | 2119 | 1858 | 1969 | 2042 | 2159 |

Causes seen:
- The filler's last 1 MiB write overshoots the limit (seed 14: 14,616 live blocks, limit 14,131). The run's deletes free a few blocks
  each, so the disk does not reopen, though the comment says the filler "takes what the run's deletes free".
- A refused writer sets `pr.size = r.sizes[ino]`, which counts bytes of writes that failed `EIO` or never returned. It then sends the same
  write again, often until the run ends: up to 292 times at offset 0. In seeds 10, 14, 19, 24 and 25 the file so retried most is empty
  (committed size 0) while the harness holds it to be 464 to 6,400 bytes long.
- The pool never grants again after the first full disk, so buffering ends for the rest of the run.

What that hides, the older plants over the same 17 full-disk seeds, drawn disks against big ones:

| Plant | Small | Big | Plant | Small | Big |
| --- | --- | --- | --- | --- | --- |
| `datasyncUnstamped` | 3 | 15 | `lossToOwnOnly` | 2 | 11 |
| `dropRefused` | 1 | 7 | `lossToAll` | 7 | 15 |
| `entryCached` | 10 | 17 | `lossKept` | 5 | 15 |
| `flushDropped` | 3 | 11 | `noReclaim` | 7 | 3 |

About equal: `noIDBase`, `noAbandon`, `retryLasting`, `lastingMissing`, `noRegister`, `openUnheld`, `handOutFirst`, `fencedServed`.
`handOutStale` (0 and 1) and `staleKept` (0 and 0) are too rare to compare.

It also leaves the new code little to do:
- **A copy is almost never refused**: 0 of about 1,200 copies in the full-disk seeds of 0 to 29, 2 of 2,944 in those of 30 to 119. The copy half
  of the excuse and of the size check is untested by the default seeds. A plant that answers a refused copy as done never acted in 9 seeds.
- The daemon seldom owes anything when a refusal comes, so a plant that forgets the file's earlier acknowledged writes at a refusal acts
  once or twice in a few seeds. It was caught in 1 of 9 seeds writing through, 0 of 9 writing back, and 1 of 27 of seeds 30 to 119.

Suggested fix: have the filler give a few MiB back from time to time and the control plane grant again meanwhile; stop a writer whose
offset was refused from retrying past what landed; add a floor on writes that succeed after the first refusal and on copies refused.
Until then, run the full-disk seeds on top of the 20, not in place of 7 of them. I tried only block-sized filler steps near the limit
with no refill: better in some seeds (19: 193 to 985; 25: 259 to 1261), worse in others, so it is not enough alone.

### 3. MINOR: the inline merge and cleaner jobs never run (ran)

`rundisks_test.go:114` (`jobs`), called from `runreps_test.go:257` (`finish`). With `panic` in place of `j.Run(ctx.Pool)`, all four runs pass
their default seeds. A counter there stays 0 over all 17 full-disk seeds, through and back, and over 14 big-disk runs with jobs allowed
on every disk. So the hook hides nothing and makes nothing false today, but it is dead code, and the commit message ("which only a disk
that fills shows") and the author's report say otherwise. They needed it, I think, only for the granted filler that was not kept.

If jobs did run, they would differ from the real node (read: `cmd/rock-solid/node_linux.go:401`, `internal/node/nodes_devloop_test.go:169`):
- The node runs a job off the loop and mails its install, so writes, other jobs and a crash can come between. Here the run and the install
  are one step, so no write races a cleaner's copy and no crash falls between them.
- `finish` looks at `out.Failed`, `out.Ask` and `out.Opened` *before* the jobs. A store that fails in an install would not panic the run,
  and an ask would be dropped.

I could not test a late install (up to 20 ms, lost at a crash): I built it, but no job ever came due. Suggested fix: delete the hook, or post
the install as `nodes_devloop_test.go` does and show in a test that a seed runs a job.

### 4. MINOR: the size check is a little loose after a refused copy (ran)

`rundisks_test.go:267` (`refusedWrite`): `r.copied = max(pr.reach, Input[3]+Output[1])`. For a copy refused whole this is the copy's *start*,
not what the file reached before. With reach 0 and a refused copy to 73,728, the ghost says 73,728, so a size up to there passes. Fix: use
`pr.reach` when the call failed. A write is right, as it starts at or below what the file holds.

### 5. MINOR: the check lowers its limit for a call that failed otherwise (read)

`rundisks_test.go:261`: `refusedWrite` acts on any call a small disk refused part of, whatever it returned. If the first send is refused, a resend lands and the
call then ends `EIO`, a right size would fail the check. I saw no way to reach it in the four runs, since none adopts a mount. Fix: lower
only when the call returned `ENOSPC`, before an adoption run draws disks.

## Answers

**1. Excuses.** Errors on another call, file, node or range are caught, as are short acknowledgements. A refusal with another cause is not
(finding 1). Lost acknowledged writes around a refusal are mostly not reached (finding 2).

**2. Existing plants.** `TestPlantedMountBugsFailTheMountsRun` and its lease, write-back, release, sized and mixed siblings catch each plant at
the same seed as `5ef4e293c` (106 s and 108 s for the first), because they never draw small disks. On drawn disks many are caught far less often.

**3. Jobs.** See finding 3.

**4. The size check.** 1,200 fresh seeds, 910000 to 910299 of each run, passed: no false failure. By case:
- Extend: right. Two writers: right, since a file has one writer at a time. Copy: loose (finding 4).
- Truncate: not covered, as the truncate, mixed and sized runs neither draw disks nor register the check. It could not be reused there as it
  is, since the ghost never falls at a truncate.
- It is an upper limit on the *committed* size only, looked at every 2,000 steps and at the end. A size too small is left to close-to-open.

**5. Structure.** `rundisks_test.go` holds three ideas: the disks and their filler, the excuse, and the size ghost. That is acceptable at 442
lines. `refusedWrite` does two things, though: it corrects the ghost and changes what the writer does next. Split it. The hooks in the
older files are one line or one field each and clear, except `finish`, which now also runs jobs and filters the filler's answers.
`run_test.go` (991 of 1,000) should lose one thing now, as the next change will not fit: `runTable`, `tend`, `hand`, `sessions`, `key`,
`acked` and `ack` (`:732-834`, about 100 lines) say what the devices and replicas are handed, and belong beside `devRep` in
`runreps_test.go` (358 lines). That leaves the run's state, its loop and its tests.

**6. A log out of room, with a control plane (#487) (ran).** The writer waits as long as the log stays out of room, with no limit seen. In the
write-back run of `internal/node`, with no other fault, I made `disklog.Log.place` answer "no room" to all but decisions for a set
time, so the store's own stall path failed the writes:

| Disks out of room | For | Longest call | Failures for room | PG intervals | Disk counted full |
| --- | --- | --- | --- | --- | --- |
| 1 (seed 16) | 5 s | 5.3 s | 14 | +7 | no |
| 1 (seed 16) | 20 s | 21.6 s | 41 | +15 | no |
| 1 (seed 17) | 20 s | 21.6 s | 89 | +40 | no |
| 3 (seed 16) | 20 s | 21.9 s | 59 | +36 | no |

No call failed unexcused, and every invariant held once room came back. Each failed write ends its PG's interval. The decision that starts the
next one may use the log's reserve, so it succeeds, the store never says *full*, the detector never marks the disk down, and the client's
resend fails again, one to two intervals a second. The author's guess was right except that the disk is not marked down.

## Planted bugs

On full-disk seeds 0 to 29 (9 seeds) unless said; "acted" counts seeds where it could show.

| Plant, at a refused write unless said | Small disks | Big disks |
| --- | --- | --- |
| `shortAck`: answered as half written | 8 of 9 through, 8 of 9 back, 9 of 9 copying (close-to-open, own writes) | cannot act |
| `taint`: also fails the next fsync or close | 8 and 8 of 9 (errno) | cannot act |
| `leakOther`: the next write of another file fails `ENOSPC` too | 8 and 7 of 9 (errno) | cannot act |
| `sticky`: the file's next write fails `ENOSPC` unsent | 4 and 5 of 9 (errno) | cannot act |
| `asEIO`: answered `EIO` | 8 and 8 of 9 (errno) | cannot act |
| `clearOwed`: the file's earlier writes are never committed | 1 and 0 of 9; seldom acts | cannot act |
| `flushLossUntold`: a refused flush is told to no handle | 4 of 9 back | 6 of 8 back |
| `flushLossRare`: one refused flush in 4 told to none | 2 of 9 back | 5 of 8 back |
| `poolENOSPC`: the daemon's own memory shortage answered `ENOSPC` | 3 of 9 back (errno) | 4 of 8 back |
| `refuseEarly`: any disk refuses one write in 8 early | 8 and 8 of 9 through and back, 7 of 9 copying, by its big disks | 5 of 5 through, 5 of 5 back |
| `refuseEarlySmall`, `refuseOver` | **none**, finding 1 | cannot act |
| `copyAcked`, `swallow` (a refusal clears a loss the handle still owes) | never acted, finding 2 | cannot act |

Two more tell nothing. `mtimeDropped` changes no behaviour, as the commit fills the time in. `attrRaised` raises the size the
daemon holds until its next fetch: it passed 18 runs, and no read showed the wrong size either.

## Not checked

- `scripts/lint.sh`, `scripts/seeds.sh`, the conformance check, the race detector and TLC.
- Plants on more than the seeds above; the rates are from 9 or 17 seeds and rough.
- Question 6 with a log that is really full rather than made to say so, for longer than 20 s, or with another fault.

I did run the four tests over their default seeds, and the commit's new tests, on a local merge with main at `eea37553`: no conflict, all pass.

## Times and waits

About 45 minutes in all. The sweep took 37 minutes beside the plants, three processes at a time. Set-up took 51 s. One of my runs for
question 6 was killed for want of memory, as I ran too many at once; run again alone, it is in the table. My second queue of plants
stood still for about 5 minutes through a mistake in my script. Nothing waited on anything outside the machine.
