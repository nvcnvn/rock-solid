# The swarm run

One seeded run holds the whole system: three voters, three storage nodes, and a volume mounted on a storage node and on a client-only node, each with a simulated kernel and three processes. Every process does one job until the run ends, and its own calls are what is checked:

| Job | What it does | What must hold |
| --- | --- | --- |
| log | Appends records to one file under its `fcntl` lock | One holder at a time; every reader under the lock finds every record let go of before |
| names | Creates, renames, unlinks and opens a few shared names | Each name's calls fit one order (Porcupine) |
| file | One writer at a time writes a file whole, others read it | Close-to-open (`sim.CloseToOpen`) |
| commit | Writes pages and calls `fdatasync`, never closing first | What it answered is in the file when the run ends, read through both mounts from their caches and from the disks; and before, wherever a process opens the file, on the other node once the writer's machine died |

**What a seed draws, before the run starts** (`drawSwarm`): which kinds of fault and which jobs are on, each with an even chance, since a run with everything on hides what one kind alone would show; copies, `write_limit`, replay window, write-back and how late messages arrive; and the whole plan of faults. Three faults in four come at a moment a call waits for its answer, and half bring a second fault within 3 s, because bugs between layers need two things at once. One seed in 8 has no fault. The plan being data, a fault can be left out and the seed run again: `-swarm.reduce` does so while the run fails the same way, and prints what is left.

**Once the faults stop,** every call must return within 20 s. Only a call on a file whose placement group flap damping stopped, by holding one of its disks down, may wait for the refill first, and nothing else may be waiting then: a wait for every call hid another group that stopped for 30 s. Then every group must be active, a new file go through each mount to the other, and some disk hold each chunk version that was acknowledged. Every invariant is checked once more at the very end, as the purges and these last calls can break one too.

**Two checks look past the calls,** at states no call of the run is likely to pay for: a group a primary has active was decided on every up member's disk, and a restarted daemon knows the lock its process holds. Without them those two bugs, planted, passed every seed.

**What a call may fail with** is what the design allows: `EIO` once its mount left its session or a killed daemon took buffered writes with it, `EIO` for a change by any process of a mount while one of them still holds a lock of a session the mount left ([Locks it lost](sessions.md#sessions-and-fencing)). Never `ENOSPC`: the run's pool has room, and a write [waits for mounts](capacity.md#write-limit) a new leader has not heard from. The run tells who holds such a lock from the processes' own calls, never from the mount, so a mount that refuses on after the holder closed the file fails it. Excused calls are counted, and the test fails when they are more than a few, or when over its seeds a fault, a job or a check never took effect: a run that excuses everything finds nothing. These counts are over all seeds, so only a plain `go test` judges them; `scripts/seeds.sh` and the gate split the seeds and judge each run alone.

**An open bug keeps its ingredient out.** A bug the run finds and nobody has fixed yet would hide the next one, so `openBugs` names it with the narrowest thing the run leaves out for it, printed with each failure. Its fix removes the row; `-swarm.open` runs with everything in. Rejected: leaving out the whole kind of fault, which would hide every other bug it finds.

**What it does not find yet.** Its planted bugs (`swarmPlants`) lie in the lock's release, its adoption and its letting go after a lost session, the chunk write's commit, and a primary's activation and recovery. Known bugs of the same layers go unseen when planted:

- A lock's key freed without what a neighbour wrote meanwhile (#367) needs a process to take the lock, write and let go while the commit of its neighbour's close is still under way. The run's commits land sooner than that. Late messages alone make the case, but nobody reads the loss: the neighbour must also let go by a plain unlock, since a close commits by itself, with another node already waiting for the lock. A job that does this under late messages comes first of what is left to build; the client's own hand-on run (`TestAReleaseCommittingOnceFailsTheHandOnRun`) holds the bug until then.
- A cut-off leader that hands a restarting node an old table (#357) needs a leader cut off, a newer table taken, that node restarted and the old leader asked first. The run makes each, but its second faults come before a new leader leads, so the order is too rare; `TestALeaderLeftBehindSendsNoOlderTable` holds it.
- A restarted replica that asks for no new interval breaks no call: it takes a write of the primary's last run that reaches a member after that member answered the new peering. The run's cut links lose messages and never hold them. The epoch model and the replica's own tests hold it.
- A primary that serves reads without its lease does no harm here: no fault cuts a storage node off from the rest while clients still reach it, so no second primary was active at any such read. `TestNoPGServesReadsFromTwoPrimaries` holds it.

Rejected: growing the write-back run instead, whose checks follow one mount's grants and whose pinned seeds each new draw would move; and drawing each fault as the run goes, which ties the faults to the schedule, so none can be left out.
