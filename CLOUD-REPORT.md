RUNNING. Question 1 is answered: the check is short, the product is right. Nothing here keeps base-stack4-d from landing. The fix of the check follows on `cloud/laterefill-b`.

# Can the late refill map old or wrong bytes? No.

- **What it holds.** A read of a disk the PG left names the kept version, and the disk answers with exactly that version whole or with nothing.
- **When it maps.** Only if the next decision keeps that version, or a later one of the same interval. If it keeps an older one, the copy is dropped.
- **What it can cover.** The next decision lists the primary's disk for the chunk again, so the copy serves nothing until that interval's own refill, and no write of that interval is ordered before it.

Run on a cluster (`internal/chunkstore`), the copy held back gated on the primary until interval 3 ended, in 13 orders: the same primary goes on; another primary leads and writes; a write right after;
the primary restarts before or after the map; the primary is down for a write; the source restarts, loses the write, is cut off, or comes back as a member and is written to; three intervals in a row;
the chunk is given up, with and without a restart. No read returned old bytes. The same 13 orders give the same results on `origin/main` (3dda5db5e).

# Why the check refuses it

The epoch spec's step for a copy that maps an interval late (`CopyMaps`), and `OwnRecovery` in the trace spec, take only an up member of the old interval as source. Disk 3 was read as a disk the PG had left.
With those two places taking such a disk, `resend-78553200` passes whole (1,543 lines, a trial edit). The gap is on main too; 25d5a8150 did not make it, it only has tables name such disks for longer.

# Found on the way, not #520, on main too

If the source goes away for good after the read, the primary's disk holds the write whole, yet the chunk reads as unfound (status 5) through later intervals and a restart. A give-up then brings the write back.
