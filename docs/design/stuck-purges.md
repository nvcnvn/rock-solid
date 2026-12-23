# A chunk a purge can't free

The [purger](freeing-space.md#the-purge-list-and-its-purger) of a metadata group frees the chunks of its deleted and truncated files, one run of entries at a time. A placement group below `min_live`, or a chunk whose newest copy no disk that is up holds, may not take a punch for hours. A purger that waited for it would stop the purge of every file of its group, and with it each write that extends a truncated one (#418). So it leaves that file's entry on the list and goes on with the others.

The file's own extensions wait, as every write to that placement group does, until its disks return or an operator [gives the chunk up](../operator/how-to/disks.md#give-up-chunks-no-disk-holds). Failing them would report damage where there is none.

## How it works

- *A placement group is remembered, not each file*, as thousands of files may have a chunk in a dead one. Once it kept a punch waiting, others to it are left without being sent until a read of the chunk is answered; one the placement table shows below `min_live` is not tried at all. The probe is a read since a punch left in flight would hold back the oldest request ID the client names, and with it both the punches it may send and the rule below.
- *A slow group is waited for.* The wait doubles each time, up to 32 s, so an entry ends on any group that answers within that. After a wait in vain the group rests four times as long, so one that answers reads and no punch costs the other files a fifth of the purger's time at most.
- *A punch given up never lands on newer data.* An entry goes only after a run in which each of its chunks was punched and answered. The client drops the old punch before it sends a new one for the chunk, so the new one names a higher oldest request, and the primary answers any late copy of the old one stale, as it does a dropped client's.
- *Left entries are tried again* when a silent group answers or a new placement table comes, and otherwise every 10 s (`PurgeRetry`), since a chunk may be found again without either. An entry left 16 chunks or more in records its progress first, so a retry starts at the chunk it stopped at.
- *What the purger remembers of them* is in memory, for the 4,096 it left first; one past that is only tried more often. A new leader knows none and waits its first second again.

## What an operator sees

`status` shows an entry left for a minute as `purge_stalled`, whatever else the purger finishes meanwhile, with the oldest such file, its chunk and placement group, whether the chunk is unfound, and how many files wait so.

## Alternatives rejected

Keeping every stuck entry's punches in flight, as a client may name no request more than 4,096 past its oldest unanswered one; a purger for each placement group, since a file's chunks lie in many and its entry goes only when all are freed; and failing the writer after a while.

The failure classes and the spec properties that check them are in [Freeing space](freeing-space.md#failure-classes).
