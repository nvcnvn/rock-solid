# A chunk a purge can't free

The [purger](freeing-space.md#the-purge-list-and-its-purger) of a metadata group frees the chunks of its deleted and truncated files, one run of entries at a time. A placement group below `min_live`, or a chunk whose newest copy no disk that is up holds, may not take a punch for hours, and one with a full disk refuses it. A purger that waited for it would stop the purge of every file of its group, and with it each write that extends a truncated one (#418). So it leaves that file's entry on the list and goes on with the others, whatever put the entry there: an unlink, a rename over the file, a truncate, or the [settle](freeing-space.md#a-gap-that-holds-bytes-is-settled) of what a [failed direct write](failed-direct-writes.md#what-the-kernels-truncate-does) left past the size.

The file's own extensions wait, as every write to that placement group does, until its disks return or an operator [gives the chunk up](../operator/how-to/disks.md#give-up-chunks-no-disk-holds). Failing them would report damage where there is none.

## How it works

- *A placement group is remembered, not each file*, as thousands of files may have a chunk in a dead one. Once it kept a punch waiting, others to it are left without being sent until a read of the chunk is answered; one the placement table shows below `min_live` is not tried at all. The probe is a read since a punch left in flight would hold back the oldest request ID the client names, and with it both the punches it may send and the rule below.
- *A slow group is waited for.* The wait doubles each time, up to 32 s, so an entry ends on any group that answers within that. It is a second again once the group was not late for 20 s and then answers within one: a file whose own chunk is slow is tried again sooner than that, so its wait still grows.
- *Silent groups share one rest.* After a wait in vain the purger tries none of the groups that answer reads for four times as long, and then one at a time, the one with the shortest wait first. So beside a first wait each, groups that answer reads and no punch cost the other files a fifth of the purger's time at most, however many they are. A group that answers its try ends the rest, so once a fault is over the others follow at once. The price is that several slow groups find their waits one after another: six that all answer after 8 s take about 7 minutes, where a rest of its own for each took 2. A new placement table has every one tried at once.
- *A punch given up never lands on newer data.* An entry goes only after a run in which each of its chunks was punched and answered. The client drops the old punch before it sends a new one for the chunk, so the new one names a higher oldest request, and the primary answers any late copy of the old one stale, as it does a dropped client's.
- *Left entries are tried again* when a silent group answers or a new placement table comes, and otherwise every 10 s (`PurgeRetry`), since a chunk may be found again without either.
- *A try costs one punch.* Each punch is a logged write on every copy, also of a chunk already freed. So an entry left again, or 16 chunks or more in, records its progress, and a retry starts at the chunk it stopped at. That punch goes alone if the last one was refused, and those behind a silent group's are not sent. The first time an entry is left it records nothing: thousands left at once as a disk dies would each cost a transaction the other files wait for.
- *Every entry gets its turn*, as `models/purge` assumes (`FairTurnsSpec`): each read of a list goes on where the last run stopped, whether a run ended at its size or before a long entry, and the pass starts over only at the end of the lists. An entry is skipped only while its drain runs or, at most 10 s, after it was left.
- *What the purger remembers of them* is in memory, for the 4,096 it left first. One past that is tried on every pass, and is not counted in what `status` shows. A new leader knows none, waits its first second again and counts their age anew.

## What an operator sees

`status` shows an entry left for a minute as `purge_stalled`, whatever else the purger finishes meanwhile, with the oldest such file, its chunk and placement group, how many files wait so, and why: the chunk is unfound; the group refuses the punch, as with a full disk; it is short of disks; or it is active and does not answer in time, when the fault is a slow disk or the way there.

An entry that does not decode is shown the same way, with the file it is of and what it holds up: the purger keeps it, as a later version may have put it and what it frees is not known, and a new leader counts its age anew. It remembers 256 such entries, apart from the files left for a chunk, so that neither takes the other's room; a file is named by what its entry is now. What ends it is a leader whose version reads it, or the end of the volume.

A give-up is not for one chunk: `pg give-up` reverts every unfound chunk of the placement group, those of live files too, so for a deleted file nobody needs it can cost other files their last writes. The status line and the operator's page say so. Rejected for now: a give-up of one file's chunks, which only this case would use.

## Alternatives rejected

Keeping every stuck entry's punches in flight, as a client may name no request more than 4,096 past its oldest unanswered one; a purger for each placement group, since a file's chunks lie in many and its entry goes only when all are freed; and failing the writer after a while.

The failure classes and the spec properties that check them are in [Freeing space](freeing-space.md#failure-classes).
