# Automation and overrides

rock-solid does the routine work of a small cluster by itself, so an operator is not the loop that keeps it healthy: a silent disk is marked down and its members refilled, a blank drive formatted, metadata exported every day. But an automatic action is a guess about intent, and the operator often knows better: the node is back in five minutes, the drive is the wrong one, the upgrade must wait for Monday. This page holds the rules every automatic action follows and the list of them; each action's mechanism lives on the page it links.

## An automatic action, end to end

A disk goes silent, and the operator knows its node is rebooting:

1. The control-plane leader's [failure detector](failure-detection.md#failure-detection) marks the disk down. `explain disk` gives the cause and whether flap damping holds it.
2. `status` shows the next step and its time, with the override that would change it: "rebuild of 128 PGs on disk 1 starts 10:21:57 unless it returns".
3. The operator runs `rock-solid node hold <node> --for 30m`. The leader commits the hold with an [audit entry](operator-tools.md#actions), and `status` now names the hold and its deadline as what holds the rebuild.
4. The node comes back within the hold: its disk rejoins and nothing is refilled. Had it not, placement refills the disk's members once the hold ends; `node refill` starts them at once.

## The rules

Where a trade-off is hard, such as how often a disk may stall before it costs more than it gives, the operator chooses through a setting that takes effect on the running cluster, and the default is ours to pick. Each automatic action keeps four promises:

- **A named override.** It can be stopped, delayed or forced by name: a command (`node hold`, `node maintenance`, `node refill`, `disk drain`, `pg pin`), a flag (`--for`, `--end`, `--force`), a pool setting or a chart value. An override at the control-plane leader commits with an [audit entry](operator-tools.md#actions); a chart value is in the Helm release's history. A hidden override, such as editing a DaemonSet the chart owns or a file on a node, is a bug in the automation, not an override.
- **It says why.** Each action taken, and each one held, shows in `status` and `explain`, where the operator already reads: what it did or will do, why, when next (a time or a condition), and the override that would change it. A held action names what holds it: the hold and its deadline, a maintenance mark, or the reason nothing can act ("no disk can take them: the pool needs another storage node"). A deadline already past is never shown as the next step.
- **Nothing that loses data is automatic.** Declaring a disk lost (`disk lost`), giving up a PG's lost chunks (`pg give-up`), restoring metadata (`meta restore`) and `node maintenance --force` past a `safe-to-stop` no are operators' commands only. Automation may wait forever rather than take one of them. Each says what it gives up and asks to confirm before it acts: `disk lost` the disk's log and the chunks only it held, `pg give-up` the PG's interval and the chunks its primary reports unfound, `meta restore` every metadata change since the export was written, `node maintenance --force` the leader's preview of the PGs it leaves short. `--yes` skips the question for a script; with no terminal and no `--yes` the command refuses rather than read its input as an answer.
- **A command first, glue second.** Each automation is a `rock-solid` command or a rule the leader runs, so it works the same on hosts and in Kubernetes ([Safe operations](safe-operations.md#safe-operations)); the chart only calls the commands, and holds no rule of its own.

## When to fix, and when to warn

An automatic fix has a cost of its own, paid on every cluster that meets the fault. Warn and fail with a clear error, rather than fix, when:

- the system would have to guess about data, such as which copy is right;
- the fix does not last: the fault comes back, and the action repeats without bound;
- it adds a step to the write, agreement or recovery path for a rare fault.

A trade-off that stays hard becomes an operator's setting, with our default. Two scripts measure a change against committed numbers:

- `scripts/fault-cost.sh` runs a fixed set of faults in the simulated cluster: a reboot, a dead node (under writes, and under reads alone), a cut network, a drive that hangs once or again and again, slow drives, a leader lost with a disk down or with a node. For each it counts how long writes stop, leader changes, down marks, chunks copied, how long a PG has fewer than all its copies, and acknowledged writes that a read or any copy lacks. The time short of copies is there because taking a disk out for longer makes every other number look better.
- `scripts/pathcost.sh --check` counts the steps of each protocol's shortest path, and those that write durable state. A spec's step may stand for several writes, so a second write in the same step is not seen.

| What the script finds | What the change may do | Checked by |
| --- | --- | --- |
| An acknowledged write lost, or a number no longer measured | Nothing but fix it: no line and no baseline covers it | `fault-cost.sh`, in the gate's tests and in lint |
| A fault that costs more than its margin allows (`scripts/fault-cost.tsv`) | Fix it, or raise the row with `fault-cost.sh --update` in the same commit, with a body line for it | `fault-cost.sh` in the gate's tests when `internal/node` or what it uses changed; the line by `fault-cost.sh --commits` in lint |
| A path with one more step, or one more that writes durable state (`scripts/path-cost.tsv`) | The same, with `pathcost.sh --check --update <model>` | `pathcost.sh --check` in lint when the model changed; the line by `fault-cost.sh --commits` |
| A number better than its margin allows | Tighten the baseline in the same change, with the same `--update`; no line | The same scripts |
| A row changed on a branch that also changes how it is measured (the scenarios, the scripts, a path's configuration) | State it with a body line, better or worse | `fault-cost.sh --commits` |
| Nothing | Land | |

The body line names the rows it covers, and the setting an operator can change, with its default as the [settings reference](../operator/reference/config.md) has it: `Trade-off: <row>: <setting>, default <value>, <reason>`, or `Trade-off: <row>: none, <reason>`. Lint prints each line it accepts beside the numbers it covers.

What no script checks stays with the reviewer: whether the setting named has anything to do with the row, whether the reason is a good one, whether the system guesses about data, and a fault nobody has written as a scenario. A case a review finds becomes a row of the table, in `internal/node/nodes_faultcost_test.go`.

## The gate's two stages

A change reaches main through the `gate` workflow ([Continuous integration](testing-clusters.md)), which stops at its first failure. It runs in two stages, so that a change that fails does so before most of its work has started:

1. `changes` lists every job of the change. Stage 1 runs what fails most for its cost, in jobs of about 5 to 9 minutes.
2. `first` passes only when all of stage 1 did.
3. Stage 2 runs everything else. Its `plan` lists the model configurations with no pass, after waiting for an earlier gate that checks the same ones; its seeds, tests and plants don't wait.
4. `gate`, the one verdict, passes only when every job of both stages did.

| Check | Stage 1 | Stage 2 |
| --- | --- | --- |
| Lint | all of it | |
| Seeds | the regression ranges of the tests in a package the change touches | those of the other tests it reaches |
| Conformance | the traces, scripted and seeded | the plants |
| Models | configurations of at most 120 s in `scripts/model-times.tsv` | the others, and those with no row |
| Go tests | | all of them |

The split follows 19 gates that failed on their own in 36 hours to 2026-12-24, against what each check costs a gate that passes. Those gates still ran fresh random seeds, which have [left the gate](#random-seeds-before-the-gate) since:

| Check | Failures | Machine hours in a median gate |
| --- | --- | --- |
| Models of at most 120 s | 5 | under 0.1; 2.7 when `scripts/models.sh` changes, for all 372 |
| Fresh seeds | 6 | 3.9 |
| Conformance traces, and plants | 2, and 1 | 0.8, and 0.7 |
| Go tests | 1 | 1.0 |
| Regression ranges | 2 | 3.3 |
| Models over 120 s | 2 | none; up to 19 when all 216 are checked |

**Each unit of work is in one stage.** `scripts/gate-plan.sh` makes one list and gives each unit a stage; stage 2's models are whatever has no pass and was not in stage 1's list, so one that stage 1 missed is still checked. `scripts/gate-stages-test.sh` compares the two stages with the plan made without them, and checks that `first` and `gate` judge every job. `scripts/gate-verdict.sh` counts a skipped job as passed only when the list planned for it is empty: a stage 2 left out after a failed, cancelled or unplanned stage 1 fails the gate.

**What it gives and costs.** With two fifths of the fresh seeds in stage 1, 11 of the 19 failures were in it, and its verdict came after a median of 12 minutes with 20 runners free, not 22. The regression ranges of the packages a change touches have that place now: they take about as long, and are the seeds a change most likely breaks. How many failures they find there is not measured. A gate that passes ends 3 to 10 minutes later, as stage 2 starts only when stage 1's longest job is done, and 10 to 12 at the median in a replay of those hours with gates queueing for runners. So stage 1's jobs are short: jobs of 15 minutes find the same failures and add 5 to 8 more.

**Whose jobs start first.** GitHub has no priorities. It starts queued jobs roughly in the order they were queued: over those 36 hours a third of the jobs that waited over 3 minutes were passed by one queued later. What helps a new gate is that another's stage 2 is not queued until its stage 1 has passed. A `max-parallel` on stage 2's model jobs was rejected: replaying those hours, stage 1 of the other gates started at most 5 minutes sooner, and a gate with 150 model jobs took up to 95 minutes longer.

**Not built: stage 1 alone for a branch in review**, whose pass the gate of the same commit would then not repeat. It needs a pass of stage 1 saved under a hash of the commit and stage 1's lists, which `changes` looks up and `first` takes for the jobs' results.

## After a fix of test files alone

A gate that failed on one wrong test has shown much about the product, and a fix that changes only `_test.go` files leaves most of that true. So the next gate leaves out each job that passed in an earlier gate run at a commit P, when P to HEAD changes only test files and the job reads none of them. The gate still runs, and passes, on the exact commit that lands, so what `land.sh` asks for is unchanged.

| What | Runs again when |
| --- | --- |
| A Go test job | a test file it reads changed, or it did not pass at P. The job `rest` always runs: a test in it reads every test file of the repository |
| A seeded test | its package's test files changed, or not all of its parts passed at P |
| A conformance or plants job | a test file under `scripts/conform-paths` changed, or it did not pass at P |
| A model configuration | it has no cached pass, as in any gate |
| Lint | always: it reads the test files as text |
| `posix`, `maelstrom`, `getting-started` | always, whole, when their paths changed: they are workflows of their own with no plan to leave a job out of |

`scripts/gate-keep.sh` finds the passes, `gate-plan.sh` drops them from its lists and the plan's summary names each with P and its run. It names as well, as `TEST GONE`, each test that P or main has and HEAD has not: a fix can turn a gate green by dropping or renaming the test that failed, and whoever lands it must see that. The gate's last job then asks GitHub again whether each one passed there, neither skipped nor cancelled.

- **Everything else takes the whole gate:** product code, `testdata`, models, `go.mod`, scripts and workflows, also beside a test file. So does a doubt: GitHub or `go list` failing, a seeded package that lost its last test file. A gate started by hand (`workflow_dispatch`) runs whole too.
- **A pass comes from its own run, never through another.** After two fixes in a row, each job is held against the run in which it ran itself, and that run's commit against HEAD.
- **Only GitHub's word counts:** runs of `gate.yml` by a push to a `gate/` branch of this repository, never a file that a branch brings.
- **Main may have moved by pages of text alone** since P, as `land.sh` allows. A page the branch itself changes takes the whole gate.
- **A seeded test keeps the range it ran at P,** though the sweep's ledger may name a newer one since: the gate at P would have landed on that range.

Before the gate, `pregate.sh` holds its passes by the same reach, and a [random round](#random-seeds-before-the-gate) stands for all but the seeded tests of the packages whose test files changed: `round.sh` runs those alone, and records them as part of the whole round, never of another part.

**What a job reads** is what the build says, plus each path outside its package that its files name by a `"../"` literal, product files included. A read in another form (`filepath.Join("..", dir)`, a walk of the folders above, `Getwd`, `go test` run elsewhere) can't be followed, so that package, and each that imports it, runs after every change of Go code, and `gate-plan.sh --unseen` fails lint until the path is a literal or the script's list says what the line reads. Lint also fails for a new script that reads source files and is not in the list.

**What it can miss.** A path put together from pieces none of which looks like one, and a script that reads source files without naming them. The nightly runs on main and the sweep run everything.

**Rejected.** Letting `land.sh` take a pass at P for the commit that lands: two commits would then share one verdict, and each reader of a gate's run would need the rule.

## Random seeds before the gate

A gate runs no random seeds, only the ranges that the sweep's ledger says main last passed, so one commit against one main and one ledger has one answer. The ledger is part of it: `seeds-main` can move a range while main stands still, and a gate that can't fetch the ledger runs each test's own first seeds (range 0), which its summary says.

A change that seeded tests can meet runs random seeds first, more of them than a gate ever did:

1. `scripts/dev/round.sh` runs every seeded test the change reaches over a fresh range. A test of a package the change touches runs for 10 minutes of one process or twice its count, whichever is more; any other twice its count. It goes on past each failing seed and replays it at main's tip.
2. A failing seed is main's bug when main fails the test there too, with the same message but for its numbers. Any other failure is the change's own.
3. A round with none of the change's own is recorded at its commit. One that found some is written down too, and the next round of that branch runs those seeds first: another draw of seeds can't hide them.
4. `lane.py` sends the change to its gate only with a recorded round, or with a reason to go without. It asks for one for Go code, and for testdata, embedded files and the list in `scripts/seeds.sh` when the gate's plan has a seeded test for them.

**How long a round counts.** For a later commit too, while nothing a seeded test may read differs: a document or a commit message asks for no new round. A rebase onto a main whose new Go code touches the same packages asks for a new round; any other rebase does not, since most rebases bring in other packages and a round takes 45 minutes. After [a fix of test files alone](#after-a-fix-of-test-files-alone) only the seeded tests of their packages run again.

**Why.** Of 34 gates that failed or were cancelled in a day, 11 were stopped by a fresh random seed, and 9 of those showed a wrong test and no product bug. Each cost a whole gate and showed one failure. One stack failed eight times, then passed at once after a whole round run by hand.

**What it costs.**

- **Runners.** A round of all tests takes about 45 minutes of 18 hosted jobs. The 10 minutes a test are cut where a round would grow past that.
- **A rare bug can land.** It can pass the round, as it could pass a gate before. The sweep then finds it on main, within hours or days by how rare it is, and `seeds-main` looks at a new range after every 10 landings.
- **What lands may never have met a random seed as a whole.** The round ran on the lane, not on the commit that lands: main's new code in other packages, the lanes of one batch and a gate still in flight under the lane were each tried alone. The gate's fixed seeds do run on that commit.
- **Main's failures can hold a change.** When main fails a test so often that over a tenth of its seeds stay unrun, the round says nothing of the change, and main's bug comes first.

**Rejected.** A longer random run inside the gate finds the same, and stops a landing for each failure. Random seeds that only warn in the gate were left out too: they cost the gate's hours, and the sweep reports the same on main.

## When automation is wrong or stuck

| Case | What handles it | Checked by |
| --- | --- | --- |
| It would act against the operator's intent | The action's named override, audited | `cmd/rock-solid` `TestDryRunSendsThePreviewAlone`, `TestActionsNeedTheLeader` |
| It cannot act (no disk to refill on, a hold, a mark) | `status` names what holds it instead of a past deadline | `internal/ops` `TestStatusRebuildWithNowhereToGo` |
| A maintenance mark or a hold outlives the stop it was for | Each ends once the node is back, or at its deadline, the mark in a new interval | `models/epoch` `ci-maint-return*.cfg`, `ci-maint-expiry.cfg`, `neg-expiry-keeps-interval`; `TestMaintenanceEndsWhenTheNodeIsBack`, `TestMaintenanceExpiryStartsInterval`, `TestHoldEndsWhenTheNodeIsBack` |
| A refill would drop a chunk's only holder | Placement refills only beside it | `models/epoch` `ci-refills*.cfg`, `neg-refill-sole-holder`; `TestPlantedPeeringBugsBreakTheOracle` |
| An action would lose data | Not automatic: only an operator's command (`internal/meta/ctladmin.go`) reaches it | (no spec checks this yet) |

## What runs by itself

| Automatic action | Who acts | Override | Shows in |
| --- | --- | --- | --- |
| Mark a silent or stalled disk down | The leader's [failure detector](failure-detection.md#failure-detection) | `node maintenance <node> --for` before a planned stop | `explain disk`: cause, flap damping |
| Take a disk that keeps flickering out of use | The leader's [failure detector](failure-detection.md#failure-detection), at the pool's `flicker_limit` | `disk undrain` to take it back, the pool's `flicker_limit` (0 for never) and `flicker_window` | `status` from the third flicker, `explain disk`, an alert |
| Refill a down disk's members after `refill_after` | Placement | `node hold --for` to wait longer, `node refill` to start now, the pool's `refill_after` | `status` "next", `explain disk` |
| End a maintenance mark or a hold when the node is back | The leader: a mark at the first good heartbeat after `node_down_after` of silence ([Writes and `min_live`](pools.md#pools-and-redundancy)), a hold as soon as the disk is up again | `--end`, the deadline; a node that never goes silent keeps its mark | `explain node`, `explain disk` |
| Retire a drive formatted again on the same device | The leader, at the first report of the device's new log: the old disk is gone and its members refill at once | None: the old drive's data is gone | `explain disk` on the old ID: retired, and which disk its drive reports as |
| Format a drive whose superblocks read zeros, refuse any other | The storage node at start | Zero the drive, or leave it out of the node's devices | `disk failed`, `status` |
| Place, replace and balance metadata voters and PG members | Placement | `pg pin`, `disk drain`, `disk undrain` | `explain pg`, `explain group` |
| Create pool 1 and set it again at each upgrade | The chart's pool hook (in-cluster) | The chart's `pool` values; `rock-solid pool` by hand | The hook's Job log |
| Export metadata daily, verified | The chart's CronJob | `metaExport.schedule` (`""` for none), `metaExport.every` | `status`: `export_failed`, `export_overdue` |
| Restart daemons whose spec or build changed, one at a time | `rock-solid upgrade`, starting only from Healthy and taking the next node once the last is back and `status` reads Healthy | `--pause`, `--resume`, `--skip`; taking each node only once `safe-to-stop` answers yes, and `--force` for one node, audited, are not built | `status`: each pod running an older spec, each daemon's build |
| Learn every storage node's address (not built) | The cluster map, from each node's own report | A `-peers` entry, which wins over the map | `explain node`: the address each peer is dialed at |

The rows not built are checklist items: [Rolling upgrade](../checklist/phase-6-restarts.md#phase-6-restarts-kubernetes-and-smb) and [Daemons learn storage nodes' addresses from the cluster map](../checklist/phase-6-repair.md#phase-6-metadata-repair-automation-and-overrides). Until they are, the [install guide](../operator/how-to/install.md) says what an operator does by hand.

## Decisions

- **Fault costs are numbers a script compares.** A drive that hangs again and again once stopped writes seven times longer after a change every test passed, and only a reviewer's own measurement showed it. Rejected: leaving it to review, which sees only the faults the reviewer thinks of; and a limit per scenario instead of a baseline, which lets a cost creep up to it unseen.
- **Every action reports itself.** Rejected: automation that acts and reports nothing, which an operator learns about from its damage.
- **Overrides take effect at once.** Rejected: overrides of an action a running daemon takes as settings read only at start, which change nothing until a restart nobody remembers to do. A `-peers` entry is the exception, read at start because it overrides the address a daemon dials from its start.
- **No Kubernetes operator yet.** Whether one in the binary adds anything these commands do not is an [open question](roadmap.md#roadmap-and-open-questions).

## Map

- Commands and their flags: `cmd/rock-solid/commands.go`, node actions in `cmd/rock-solid/nodeact.go`, the upgrade walk in `cmd/rock-solid/upgrade.go`.
- The disk record (down, lost, retired on a new log): `internal/chunkstore/disks.go`.
- What `status` says of a rebuild, a hold or a retired disk: `internal/ops/rebuild.go`.
- Chart values: `charts/rock-solid/values.yaml` (`pool`, `metaExport`); the export CronJob `charts/rock-solid/templates/metaexport.yaml`.
- Specs: `models/epoch` (maintenance expiry, refills).
