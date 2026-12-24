# The testing fleet

The seed sweep's rate of new bugs per thousand seed-hours ([Testing strategy](testing.md#the-seed-sweep)) is worth more the more seed-hours it counts, and most of the cores we have sit idle most of the time: the M4 Pro between agents' runs, the SYS-2 box between gates, the laptop at night, and machines borrowed later for a while. The fleet keeps every idle core of every one of them sweeping, and gives each back to its owner within one chunk of work. Its second kind of chunk is a slice of a queued mutation run, of a spec or of a Go package.

## A sweep chunk, end to end

1. Every minute the loop on the Mac (`tools/fleet`) asks each host in the list of machines, over ssh, how many of its cores and how much memory are idle.
2. For a host with idle cores, the fleet lane of `tools/sweep` picks the first block of seed units that no ledger row and no running chunk holds, as many units as those cores run in a chunk's minutes.
3. The Mac pushes the head of main into the host's `~/rock-solid`, makes a worktree of that commit there, and starts `scripts/fleet-chunk.sh`, which runs `scripts/seeds.sh` over the chunk's units on its cores.
4. Every 30 seconds the loop probes every host again; a host whose owner came back has its chunk ended (see [Promises](#promises)).
5. When the chunk ends, the Mac fetches its output by `tar` over ssh and records it with `scripts/sweep-record.sh`, as a workflow's record job does: a ledger row on the `sweep-ledger` branch and, for a failing seed, an issue labelled `needs-triage`.
6. The loop's triage pass replays that seed and classes it by the model ([Triage of a failing seed](protocol-models.md#protocol-models)).

## Promises

- **The owner comes first.** The fleet starts nothing on a host where an agent's run holds the boxrun heavy lock or waits in the resource ledger, or outside the host's window, and ends a chunk already running there within a minute of the owner's return, unrecorded. A chunk lasts at most about 15 minutes, so a host is back within one chunk of work.
- **No two chunks share a seed, and none is skipped.** A fleet chunk takes only units no ledger row and no running chunk holds, the lanes' ranges are disjoint, and a unit whose chunk ended early is picked again.
- **A host holds no GitHub token.** It gets code by `git push` and returns files by `tar`; only the Mac holds a GitHub token, writes the ledger and opens issues.
- **A host's output is read as untrusted.** Its files go into public issues, so `tools/sweep` reads only regular files there: a link to one of the Mac's files reads as missing.
- **A record is written once.** Recording a chunk again adds no row and comments no issue again, so a retry neither counts seed-hours twice nor spams an issue.

## When something fails

| Case | What happens | Checked by |
| --- | --- | --- |
| The owner returns, or a window closes | The host reads as having no idle core, and its chunk ends within a minute, unrecorded; its units are picked again | `tools/fleet` `TestIdleCoresFollowLoadResAndPolicy`, `tools/sweep` `TestFleetChunksFillGapsAndShareNoSeed` |
| A host stops answering | Probes run on every host at once, each with a time limit, so it delays no other host's yield; a mutation slice listed on it is taken by another host once it is older than its minutes and three more | `TestALostHostsSliceIsTakenByAnother` |
| GitHub hangs while a chunk is recorded | Yields go on; the chunk's directory stays, and `tools/fleet record <chunk>` records it later | `TestAHangingRecordDoesNotDelayAnotherHostsYield`, `tools/sweep` `TestRecordingAFleetChunkTwiceAddsOneRow` |
| A mutation slice fails on one host | Its run goes on on the others, since a full disk or an offline fetch fails one host; a second host's failure fails the run, since a fault of the spec (an unmutated configuration that fails, a spec SANY rejects) fails on every host | `TestASliceFaultIsRetriedElsewhereAndALateSliceDropped` |
| A chunk's file links outside its directory | Read as missing | `tools/sweep` `TestRecordPostsNoFileAPartLinksTo` |
| A check across a test's seeds runs on a part holding one or two | It may fail naming no seed (`test@?` in the ledger): the test's to fix | (no test) |
| A host slower per core than the hosted runners | Its chunk overruns its minutes: open, below | (no test) |

## How it works

**A coordinator pulls; hosts get only code.** One loop on the Mac reads the list of machines, probes the hosts and starts chunks. A borrowed machine joins with an ssh key, Go and git on its `PATH` (from `~/.profile`), and a line in the list; the fleet makes its clone. Rejected: a GitHub self-hosted runner per machine, as the night lane has. A runner takes one job whatever its idle cores, needs a token that can write to the repository on a machine we only borrow, and has no notion of its owner coming back. The night lane's runner moves onto the fleet once the fleet sweeps its lane.

**Idle.** On Linux a host's idle cores are its threads less its 1-minute load, rounded up, at most the cores its line gives the fleet, less the cores it reserves for its owner; its memory is `MemAvailable`, at most its line's. On the Mac they are what the resource ledger (`res`) leaves free after every waiting request, and a chunk there reserves its cores through `res run`, so agents and the fleet share one ledger and the fleet never queues ahead of an agent. A host whose line names a window (`22:00-07:00`, the Mac's local time, spanning midnight if it ends before it starts) counts no idle core outside it; an `idle-only` host counts none while anything else runs there (a load of 1 or more, or another reservation in `res`). On a host with `~/runs/capped` (the box, the laptop) a chunk runs under its cap, as boxrun runs do; the laptop's cap refuses while its night runner is active. Rejected: sampling `/proc/stat` for busy time, which needs two reads a probe apart for what the load average already gives.

**Agents first.** The yield checks run before each pass records or starts anything, and every call to GitHub, a host or `go run` has a time limit. Rejected: a chunk holding the heavy lock itself, which would make an agent's `boxrun.sh` run wait out the chunk; a chunk is cheap to lose, an agent's wait is not.

**Chunks.** A chunk is at most `-minutes` (15) of seeds on the cores it was given. The fleet lane's ranges start at 2³⁰, above the night lane (from 2²⁰) and the hosted lane (from 2²⁰ + 2²⁵). A range is cut into 64 units, and a chunk is an aligned block of a power of two of them, as many as its cores run in its minutes at the median CPU minutes a unit took in the last ten hosted parts that passed; so it is one `scripts/seeds.sh` run with `SHARD`, `SHARDS` and `JOBS` set. Its ledger row's range is 2³⁰ plus its first unit, and its jobs column holds its units, so `tools/sweep` knows which units are taken. A block a killed chunk left is the next pick for a chunk as wide, and narrower chunks fill the units wider ones left between them. A host runs one chunk at a time, sized when it starts: a load that falls during the chunk is taken by the next one. Rejected: a whole range per chunk, hours of CPU that a returning owner would wait out; and one fixed unit per chunk, which leaves a big host's cores idle while `seeds.sh` runs a test's few seeds of the unit and its startup costs dominate.

**Seeds in small parts.** A unit of a test with few seeds, split again across a chunk's processes, leaves most processes no seed; `internal/sim/seeds` skips a test whose shard holds none, since a check across the seeds a process ran (a test asserting that some restart restored a compacted base) fails on none.

**Mutation slices.** A [spec or Go mutation](protocol-models.md#protocol-models) run queued by `fleet mutate` runs at the commit it was queued at, cut into 64 units: unit u holds every mutant whose index is u modulo 64. A slice is `scripts/specmut.sh` run by `scripts/mutate-part.sh`, or `scripts/gomut.sh` by `scripts/gomut-part.sh`. A spec's slice takes the most units, a power of two, that give each of its TLC runs a unit, one run per core with a 2 GB heap; a Go package's takes one unit, a mutant at a time with each test split across the cores as a sweep chunk's seeds are. The fleet ends a slice after the chunk's minutes. Each TLC run's or test's verdict stays in the cache of the host that ran it, so a slice cut short is taken again first by the same host and reruns only the runs it was cut in; another host takes it only when no other unit is left. A run on a mutant may take `LIMIT`, pinned at 600 s, so slices start only when the loop's minutes are at least 12: a shorter slice would never cache such a run, and would be cut and retaken for ever. A slice that ran to its end comes back to the Mac as a sweep chunk's output does, unless another host has run its units meanwhile; once every unit has run, the Mac joins the slices' tables into the run's report, in the order one run over every mutant prints. Seeds come first: a host runs a slice only after a sweep chunk, so a queued run takes at most every other chunk, and only hosts reached by ssh, the Linux ones, run slices, which keeps hours of TLC off the M4 Pro. Rejected: strict priority behind the sweep, which never runs out of ranges and would never start a slice; and sizing a slice by its mutants' cost, unknown until they run (a survivor of the epoch model costs every configuration's full run, a killed mutant seconds), where the cache makes a time limit cost only the TLC runs in flight.

**Triage.** The loop runs `scripts/triage.sh` on each open issue labelled `needs-triage`, one at a time, at start and every 10 minutes, from its own worktree at the ref it sweeps. The script reserves its replay and TLC through `res`, so they wait for agents like any run, and limits each step from when `res` grants it, since the wait has no bound. It takes the commit, test and package from the issue's first line, which the Mac writes, the seed from the replay under it, and replays only a commit of `origin/main`. An issue with no such replay is labelled `triage-failed`; one whose triage stopped is tried again when the loop restarts, commenting again only when its last comment is not that class's. The loop's end stops it with a TERM, on which it removes its worktree and work directory.

**What it runs next.** Soak runs on Linux hosts that allow `sudo`, and the `deep` TLC runs, each a new kind of chunk with its own record.

## Next: the gate on the fleet

The merge gate moves off GitHub onto the fleet: GitHub's hosted runners keep the sweep and other work checked later, and the fleet runs the gate's parts (lint, `go test`, seeds shards, models, conform, `posix`, `maelstrom`) on our machines over ssh, and a change lands on green from them. The shape this item builds for it:

- **Work has priority classes**: the gate, then agents' `boxrun.sh` runs, then the sweep and soak. The probe and yield that give a host back to its owner give it to a higher class: work of a higher class waiting for a host ends that host's lower-class chunk at the next probe, unrecorded, and starts in its place. Agents' runs already reach hosts this way: `boxrun.sh` books each in the host's own ledger (`~/runs/res` on Linux, `res` on the Mac), several at once when they fit, and the fleet yields to a run booked there or waiting for room. A gate part books in the same ledgers, ahead of agents' runs, rather than in a queue the fleet keeps.
- **A unit of work is a command at an exact commit** in a clean worktree on its host, pushed there as a chunk's commit is now, with the cores and memory it needs; one host may run several units when they fit. A gate part is sized by the job it replaces, not by idle cores, and waits for a host that fits.
- **Its result is a record the Mac posts**: a sweep chunk's is a ledger row and issues; a gate part's is a GitHub commit status on its commit, so `scripts/land.sh` lands on the statuses the fleet posted as it does on workflow runs now.
- **A gate result is evidence bound to its commit.** Before and after the run the host checks that `HEAD` and `HEAD^{tree}` are the commit and tree expected and that `git status --porcelain` is empty; the log starts with the commit, tree, host and its Go, TLC and kernel versions, and is kept on the Mac under the commit with its hash. The Mac alone posts the status on that sha, carrying the hash and a link to the log; hosts never hold a GitHub token.
- **Only trusted hosts run gate parts**: the list of machines gains a column, `trusted` yes or no, rather than a list in the code. Ours are trusted (the Mac, the SYS-2 box, the Mac's Lima VMs, and the laptop within its policy and under its cap); machines borrowed later are not, and only sweep.
- Not yet decided: whether a gate part retried on another host after its host failed counts as one run, and how a gate part reaches a host with the root it needs (`posix`, the soak).

## Operating it

`scripts/fleet.sh start` builds `tools/fleet` from the checkout and runs its loop in the background (`stop` ends every running chunk, unrecorded, then the loop; `log` tails it); on the Mac launchd keeps it instead, by `scripts/dev/loops.sh on fleet` and `off fleet`, and `start` and `stop` refuse there. `scripts/fleet.sh status` is the view to see whether cores sit idle: whether the loop runs, by launchd or the pid file, then per host its cores, idle cores at the last probe, the chunk it runs and since when, the seed-hours its recorded chunks gave today and this week, and why it runs nothing ("outside 22:00-07:00", "a boxrun run holds the heavy lock", "1 waiting in res", unreachable), then each mutation run and how many of its units have run. `scripts/fleet.sh mutate <model> [cfg ...]` queues a spec mutation run at the head of main (`-ref` another commit), on the model's `ci` configurations or those named; `scripts/fleet.sh mutate [-sites re] <package dir> [test ...]` queues a Go mutation run, on the package's seeded tests or those named. The commit queued needs `scripts/mutate-part.sh` or `scripts/gomut-part.sh`. `-dry-run` prints ledger rows, issues, comments and labels instead of pushing and posting them. One loop runs per repository (a lock in its git directory), whatever its fleet directory.

The loop is the binary built when it started, whose commit `status` prints, and runs the scripts of the commit each chunk runs at: `scripts/fleet-chunk.sh` keeps its arguments, so a loop older or newer than the commit launches it alike.

Everything the fleet keeps is in `~/.cache/rock-solid/fleet` (`FLEET_DIR`): `state.json`, a line per chunk in `chunks.tsv`, the Mac's worktrees, the chunks fetched back, `triage/`, and a directory per mutation run in `mutate/`, holding its slices' tables, `report.md` once every unit has run, `fault-<host>` naming a slice that failed there (its output kept in `out/`) and `failed` once two hosts' have. A failed chunk's directory stays with its seeds log and dump.

The hosts are the lines of `scripts/dev/machines`, the list every daily tool reads, whose `fleet` column is not `-`; it gives the cores always left to the host's owner and its policy (`always`, `idle-only` or a window), and the cores and GB the fleet takes at most are the machine's own. A host's address is in the private `dev-hosts` file. The loop reads the list as it starts: after a change of it, `scripts/dev/loops.sh off fleet`, then `on fleet`.

Open: hosts run seeds at different speeds per core, and a chunk is sized at the hosted runners' speed, so a slower host overruns its minutes; a measured speed per host would size it.

## Map

| What | Where |
| --- | --- |
| The loop: probes, yields, chunks, slices, triage | `tools/fleet` (`main.go`, `hosts.go` the hosts and idle cores, `mutate.go` the slices) |
| Picking a fleet chunk's units, recording it | `tools/sweep` (`fleetBase`, `fleetUnits`), `scripts/sweep-record.sh` |
| Start, stop, status, queue a mutation run | `scripts/fleet.sh` |
| One chunk on a host | `scripts/fleet-chunk.sh`; slices `scripts/mutate-part.sh`, `scripts/gomut-part.sh` |
| Triage of a new issue | `scripts/triage.sh` |
| Seeds a part holds | `internal/sim/seeds` |
