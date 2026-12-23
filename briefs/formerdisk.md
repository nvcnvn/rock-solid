# The disk a placement group left is remembered until its successor has recovered (#498)
You are alone on a cloud machine with 4 CPUs and 15 GB, as root. The project is rock-solid, a distributed file system in Go. A coordinator reads your result; nobody answers questions meanwhile.
THE ISSUE, whole, is at the end of this brief. THE BASE: origin/cloud/base-modelgaps2, tip 0060fc415, on 7d0285cb1 (at the gate now); it has the model configuration that found the order and the excuse to take out. Another session checks that base meanwhile.
FIRST: `git fetch origin "+refs/heads/main:refs/remotes/origin/main" "+refs/heads/cloud/*:refs/remotes/origin/cloud/*"` (with --unshallow if the clone is shallow). Our tools for a cloud machine are on origin/cloud/base-devmac-3: make a worktree of it and run its scripts/dev/cloud-setup.sh once (as root). Read CLAUDE.md. Start long programs without nohup. internal/node and internal/chunkstore take 8 to 9 GB each as one process, so run those alone. One TLC run takes about 4 GB.
DO, on a new branch cloud/formerdisk from that tip, in the project's order (model first, then code):
1. The spec: the rule in NewIntervals of models/epoch/epoch.tla, the excuse for #498 out of PrimarySource, a negative that breaks when the rule is gone, its row in scripts/model-rules.tsv and the times. The rule must not keep a disk named for ever: say what ends it, and check it (a disk that is dead, a group given up, a disk removed for good, a pool deleted).
2. A scripted Go test of the exact order of the issue: a valid state, the few events, then the read of the acknowledged write. It fails before the fix.
3. The code: e.Left in internal/chunkstore/placement.go. The table is state that every node holds: does its encoding change, how large can the list grow (bound it), does an operator see such a disk in `status` or `explain` as one that must not be wiped? wiping or reusing a disk that is still named: what happens?
4. The plant for the rule, conformance traces (`scripts/conform.sh` for epoch), docs/design where the rule belongs, with why and what was rejected (the issue has both).
CHECKS at the end, on the tip: scripts/lint.sh with MODEL_GATE_BASE=7d0285cb1 (govulncheck is skipped here: fine); every ci and negative configuration of models/epoch that the change reaches and that ends within 1,200 s; whole packages internal/chunkstore, internal/node, internal/meta, internal/ops, cmd/rock-solid and the others that import a changed one (`go test -count=1 -timeout 60m`); scripts/fault-cost.sh; `scripts/pathcost.sh --check epoch`; scripts/conform.sh for epoch: scripted, seeds 0 to 9 and the plants you touch; the seeded tests of chunkstore at their own counts.
The shortest change that holds. Comments only for what code cannot say. Files by topic; the 1,000-line limit is about structure. The commit message is the explanation, in plain words for a reader outside the specialty: what a user would have seen, how it happens, what changes, what was rejected; "Fixes #498".
PUSH only the new branches `cloud/formerdisk` and `cloud/formerdisk-wip`; no force. At the very end CLOUD-REPORT.md as the last commit: what you did, the decisions, the checks with times and states. Never another branch, never main, delete none, start no workflow, open no pull request, issue or comment. Set the git author to the one of the newest commit on origin/main. No tokens, keys or addresses in what you push. Commit trailer: Co-Authored-By and Claude-Session as in the newest commits on main. Keep the session busy while runs go on: this machine is paused when you are idle.
YOUR LAST MESSAGE: done or not, what is open, the checks, in under 12 lines. Take up to five hours.

# Issue #498
chunkstore: the table forgets the disk a PG left while it holds the last copy, when a report is late between two losses

When a disk leaves a placement group (PG), the table keeps its name until the disks that stay have everything. In one order of events the table drops the name too early, just as the last other copy is lost. The disk still holds the acknowledged write, but nothing reads it there any more.

It takes two faults (each a restart that passes a lost log record) and a late message. The PG has copies on disks 2 and 1, and disk 3 has just left it:

1. A write is acknowledged and is on all three disks. Interval 3, on disks 2 and 1 alone, activates and recovers. Its primary reports both, in separate messages.
2. The table takes "recovered". "Activated" is late. Until it arrives the table still names disk 3, through its list of past intervals.
3. Disk 2 restarts and has lost the write. It asks for a new interval. Interval 4 lists it, and disk 1 is the only member with the write.
4. Before disk 2 is refilled, disk 1 restarts and has lost the write too. It asks for interval 5.
5. The table now takes an "activated" report, of interval 3 or 4, and drops the past intervals, and with them disk 3.
6. Interval 5 finds no copy. The PG does not serve the chunk, though disk 3 has it.

Nothing wrong is served: reads fail until an operator acts. If step 5 comes a moment later, interval 5 reads the write from disk 3 and nothing is lost.

**Proposed rule:** when a new interval starts, every disk the table still names stays among the PG's former disks until that interval recovers. It needs no extra message, and peering waits for nobody new. In the code that is `e.Left` in `internal/chunkstore/placement.go`: a new interval adds the previous interval's members to it, but not those of the older intervals in `e.Past`. In the spec it is `rc` falling back to `la` in `NewIntervals`.

**What TLC says**, on `ci-former-lost` of branch `modelgaps2`, with its excuse for this case taken out of `PrimarySource`:

| Rule | Result |
|---|---|
| "Activated" counts only for the current interval | breaks `PrimarySource` in 28 steps, 141,284 states: interval 4's own report drops disk 3 just the same |
| The same, and not once a member has asked for a new interval | passes, 299,657 states. Not proposed: the last activated interval then lags, so peering must reach members of older intervals |
| The proposed rule | passes, 892,756 states. With one table more, so that interval 5 has room after the late report, no break in any state up to depth 35 (3.2 million states; stopped by its time limit) |

**What no such rule saves:** both reports arrive before the first loss. The table has then rightly forgotten disk 3, as every member held the write, and two losses take both copies.

The order comes from the model and from reading `placement.go`; no Go test plays it yet. To do: the rule in the spec with a negative, the Go code with its plant, a scripted test of the order above, and then removing the excuse from `PrimarySource`.

