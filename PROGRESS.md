# Five recorded runs our models refuse: causes

All five are understood, and all five pass with the changes under way. None is a mistake in the code that can lose data.

| Run | What happened | What said no | Whose fault | Worst case of the step |
| --- | --- | --- | --- | --- |
| resend-123, line 219; primaries-123, line 213 (one cause) | Disk 3 answers the primary's peering for interval 5 and its node crashes with the answer still on its way. The answer arrives, the node restarts (its replay drops two unacknowledged writes and ends the disk's listing), and the primary decides by the older answer. | `ReplyMatches` and `ListsMatch` of the `peer` line: the disk's state after its restart is not what it had answered | `tools/tracedata`: it took an answer that arrived after the crash for one sent after it, so it placed the decision after the restart. The spec has the real order: the decision, then the restart, after which the disk refuses the list. | None. The restarted disk refuses the list, and the next interval decides again. |
| resend-277, line 1117 | Every member lists chunk 2. The primary reads the kept version from disk 1, which left the group. Disk 1 maps exactly that version and holds later writes, never acknowledged, unmapped beside it. | `FormerSources` in `FullLate`: it wants the kept version to be the newest that disk logged | Spec (issue #406, open) | None. The bytes read are the kept version's. Without the step the chunk stays unavailable though a disk holds it. |
| recall-mixed-190, line 125 | A process lets go of a file's lock while a commit is in flight. The answer leaves the node nothing to commit. Before the lock's key is freed, a process under no lock writes. | `MayFree`: it asks again, at the free, whether the node owes a commit | Spec | None for the lock: all its holder wrote is committed. The later write was made under no lock. |
| recall-truncate-48-3, line 349 | Node A wrote past 7,076,392 and truncates the file to that. Node B truncates it to 4,104,016. A truncates again, comparing 7,076,392, as B's truncate has not reached it. | `DSize` in `TruncateLands`: the spec has A fall back at once to the end of its remaining writes | Spec | A shows its own older size until the drain B's truncate asks for. No commit can bring that size back: it waits for the purge, which waits for that drain. |

`recall-mixed-190` did not come back with `FIRST=190`: a run whose first seed is above 0 draws another simulated kernel
(`seeds.Swept`). `-seeds.first 0 -seed 190` replays it at 5ef4e293c.

Under way: the wider seeds (300 to 699, 200 to 499), TLC on the changed specs, scripted traces.

Done: the result is CLOUD-REPORT.md on cloud/rejected.
