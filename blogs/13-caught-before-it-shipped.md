# Caught before it shipped: the bugs rock-solid's models, plants and seeds found

[Testing for trust](12-testing-for-trust.md) explained *how* rock-solid tests itself: a
deterministic simulator, a hostile simulated disk, invariants, protocol models checked by TLC and
the code's runs checked against them. This post is the other half: what that machinery actually
caught, told as case files. Each one says what the bug would have done to someone running the
cluster, the shortest sequence of steps that shows it, the fix, and the lesson that carried over
to the next design.

Most engineers never meet TLA+ or TLC, and the words make them sound more exotic than they are.
So the post starts by taking the mystery out: what a model is, using a few lines of a real spec,
and why a checker that never fails proves nothing. Then come the cases, then how the Go code is
held to the model, and finally what all of this costs and what it still cannot see.

Each section starts with an **In plain words** box, which is enough to follow the whole post.
The **How it works** part after it has the details, with the file, configuration and test names
so every claim can be checked against the repository.

## Words you need

- **Chunk, version, primary, PG.** rock-solid stores file data in 4 MiB **chunks**, each copied to
  a few disks. A **placement group** (PG) is the set of disks that hold a group of chunks; one of
  them, the **primary**, puts every change to a chunk in order by giving it a **version** number
  higher than every version before it. A copy with an older version is out of date and gets
  replaced. See [post 02](02-chunks-and-placement.md).
- **Recovery.** Copying a newer version of a chunk from one disk to another that lacks it, after a
  disk was down or a new one joined.
- **Punch.** An order to zero a chunk and free its blocks. A punch is ordered by the primary like a
  write, so it is just a newer version that holds no data.
- **Session, fence.** A client daemon's registration with the cluster, kept alive by a lease. Once
  the lease lapses the cluster **fences** the session: every storage node refuses its requests,
  even ones still on the wire. See [post 09](09-rwx-filesystem-and-cache-coherence.md#sessions-and-fencing).
- **Invariant, liveness.** An invariant is a rule that must hold at every step ("no acknowledged
  write is lost"). A liveness property says something good eventually happens ("the group elects a
  leader"). Breaking an invariant loses or corrupts data; breaking liveness hangs.
- **Seed.** The number that starts a simulated run's random generator. The same seed replays the
  same run exactly, so a failing seed is a bug you can replay at will.
- **Plant.** A known bug that a test can switch on in the real code, to show the test notices it.

## What a model is, without the jargon

> **In plain words.** A TLA+ model, or spec, is a list of every step any part of a system may
> take, written as "this step can happen when these conditions hold, and here is what it changes".
> It leaves out everything else: no bytes, no sockets, no retries, just the decisions. TLC is a
> program that starts from the first state and tries every step that is allowed, then every step
> after that, and so on, until it has seen every state a small cluster can reach (three disks, two
> chunks, one crash). If any state breaks a rule, it prints the shortest list of steps that gets
> there. A test tries the orderings someone thought of, or that a seed happened to hit; TLC tries
> all of them.

Think of a board game with a rule book. A test plays a few games and checks nobody cheated. TLC
plays every possible game up to a hundred moves and shows you the shortest game in which the rules
let someone win illegally. The bug it finds is not in how the game is played; it is in the rule
book.

### How it works: four lines of the volume deletion spec

When you delete a volume, its chunks are spread over every disk of its pool, and nobody keeps a
list of where they are. So each disk **sweeps**: it scans its own index for the volume's chunks,
punches each one it finds, and reports itself swept after a pass that finds nothing. Once every
disk reported, the volume's record is dropped for good. The spec is
[`models/voldel/voldel.tla`](../models/voldel/voldel.tla). Its state is a handful of variables:
for each disk and chunk the version held (`ver`) and whether it holds data (`live`), the volume's
`record` (`"live"`, `"deleting"` or `"gone"`), and the set of disks that reported `swept`.

Here is the step that ends a disk's pass:

```tla
EndPass(d) ==
    /\ d \in active /\ pending[d] = {}
    /\ active' = active \ {d}
    /\ swept' = IF ~found[d] \/ ~EmptyPass THEN swept \cup {d} ELSE swept
```

Line by line:

1. `EndPass(d)` is a step disk `d` may take. TLC tries it for every disk, in every state.
2. `/\` means "and". The first line is the guard: `d` is in a pass (`active`) and has punched
   everything the pass found (`pending[d]` is empty). If the guard is false, the step cannot happen
   in this state.
3. A primed variable (`active'`) is the value *after* the step: `d` is no longer in a pass.
4. `d` joins `swept` if its pass found nothing. `EmptyPass` is a switch for the design's rule "a
   disk reports swept only after a pass that found no live chunk"; with the switch on, `~EmptyPass`
   is false and only `~found[d]` counts.

And the step that drops the record:

```tla
Gone ==
    /\ record = "deleting"
    /\ IF EveryDisk THEN swept \cup lost = Disks ELSE up \subseteq swept
    /\ record' = "gone"
```

The record goes once every disk reported or was declared lost (with the `EveryDisk` rule on), or,
with the rule off, once the disks that happen to be up reported. Finally, the rule TLC checks in
every state it reaches:

```tla
NoChunkOfDeletedVolume == record = "gone" => \A c \in Chunks : ~NewestLive(c)
```

"Once the record is gone, for every chunk, its newest version holds no data." Older copies may
linger; recovery will replace them with the newest version, which is a punch. But if the newest
version of some chunk still holds data once the record is gone, nobody will ever sweep for it
again: the pool never gets that space back, and data the user deleted stays on a disk for good.

That is all a spec is: variables, steps with guards, and rules. The whole voldel spec is under 300
lines. The design document ([Freeing space](../docs/design/freeing-space.md#freeing-space)) says
in prose why each rule exists; the spec says exactly what the rules are, precisely enough for a
program to try every ordering of them.

### Why tests miss what TLC finds

A simulator run takes one path through the states: at each step the seed picks one thing to
happen. A bug that needs a disk to go down at one exact moment, a recovery copy to happen at
another, and a crash at a third is a path a seed hits once in millions of runs, or never. TLC does
not sample; for a small cluster it walks every path, and the shortest trace it prints is usually
six to ten steps that a person can read in a minute. Amazon's engineers reported the same thing:
their models found a 35-step data loss in DynamoDB that design reviews, code reviews and fault
injection had all missed ([protocol models study](../studies/protocol-models/README.md)).

The catch is the word *small*. TLC proves the rules for three disks and two chunks, not for a
thousand. The bet, which the industry's experience supports, is that protocol bugs show up in
small configurations: a lost-write race needs two or three actors, not a thousand.

## A checker that never fails proves nothing: planted bugs

> **In plain words.** A smoke detector that has never beeped is either in a house that never had
> smoke or is broken, and you cannot tell which by looking at it. So you press its test button.
> rock-solid does the same to every rule: for each rule the design states, a second configuration
> switches that one rule off and must make TLC fail. Then the same rule is switched off in the Go
> code, and a test must fail too. If either check stays green with the rule gone, the rule was
> never being tested.

### How it works: one rule, end to end

Every rule in a spec is a boolean switch, like `EmptyPass` above. The normal configurations
(`ci-*.cfg`, `deep-*.cfg`) turn every switch on and must pass. Each **negative configuration**
(`neg-*.cfg`) turns one off, names the property it expects broken on its first line, and must
fail. The seven models have nearly two hundred of them.

Take `EmptyPass`, the rule that a disk reports swept only after a pass that found nothing.

**In the model.** [`models/voldel/neg-done-on-send.cfg`](../models/voldel/neg-done-on-send.cfg)
sets `EmptyPass = FALSE` and starts with `\* expect: NoChunkOfDeletedVolume`. TLC breaks the rule
in a few steps:

1. A write puts chunk C on disk d1.
2. The volume is deleted.
3. d1's pass finds C, sends its punch to the primary, and, the rule being off, reports swept.
4. The primary fails with the punch never ordered (punches can be lost; that is why passes repeat).
5. d2 and d3 sweep, find nothing and report swept.
6. The record is gone, and C on d1 still holds data in its newest version.

Seen from the rule's side, this is why it exists: a punch sent is not a punch done, so only a pass
that found nothing proves the disk is clean.

**In the code.** The sweeper, `internal/chunkstore/sweep.go`, carries a `sweepPlants` struct whose
fields are always false in production. One of them, `sweptOnSend`, makes `Next` report the disk
swept at the end of a pass that sent its punches, exactly the rule the negative configuration
removes. `TestADiskIsNotSweptWhileAPunchIsUnanswered` leaves a punch unanswered: with the plant on
the disk reports itself swept while it still holds the volume's chunk, and with it off it does not.
The simulated cluster checks the same after every run by the invariant `once every disk swept a
deleted volume, none of its chunks holds data in its newest version`, the Go twin of
`NoChunkOfDeletedVolume`.

**The link between them.** [`scripts/model-rules.tsv`](../scripts/model-rules.tsv) has one row per
negative configuration:

```text
voldel/neg-done-on-send	chunkstore.sweptOnSend	TestADiskIsNotSweptWhileAPunchIsUnanswered
```

`scripts/model-gate.sh`, run by lint on every commit, checks that every negative configuration has
a row, that the named plant exists in that package and that the named test's file uses it. A row
can also say `open` and name the unticked checklist item that owes the plant, or `none` with the reason no plant could break a run
because something else enforces the rule too. Most rows, over 150, pair a model rule with a Go
plant and the test that catches it.

So a rule is covered three times: TLC shows the protocol needs it, the negative configuration shows
the model notices it missing, and the plant shows the code's tests notice it missing. Before
changing a file that holds a plant, `scripts/model-gate.sh for <file>` lists the rules it carries,
which is the short way into a spec that, for the epoch model, runs past 3,000 lines.

## Case files

### Case 1: deleting a volume, three times over

> **In plain words.** A design review of volume deletion claimed the model needed no change for
> three new code rules. The reviewer did not argue; they added the missing steps to a copy of the
> model and let TLC answer. It found two ways to leave a deleted volume's data on disk for good,
> and a check of the fix found a third. All three were the same mistake: the model did in one step
> something the code does in two, deciding something and that thing actually landing on disk, and
> the gap between them is where the bug lived.

What the bug does to a user, in all three: a deleted volume's chunk outlives the sweep. The pool
reports the space as in use forever, and data the user deleted, perhaps a tenant's, stays readable
on a disk that nothing will ever sweep again. No error is raised; the record simply goes.

#### 1a. A lost disk counted as swept

The design text said "a disk declared lost or removed counts as swept", which sounds obvious: its
data is gone. But the model had no lost disks at all, so nothing had checked that sentence. The
reviewer added a `Lost` step that erases a disk's copies and counts it swept (the `LostSwept` probe
in their notes), and TLC printed:

1. A write puts chunk C on d1.
2. The volume is deleted.
3. d2 and d3 each run a pass, find nothing and report swept.
4. Recovery copies C from d1 to d2.
5. d1 goes down and is declared lost before its own pass.
6. The record is gone, and d2 holds C with data, as its newest version.

Nothing here is unusual. Recovery copies chunks onto disks at any time, a report is never taken
back, and removing a disk is a normal operator action.

**The fix.** Declaring a disk lost starts a new round that voids every report, and each disk must
sweep again from a pass started after the table that dropped the disk (the `LostResets` rule). The
model now has `Lost(d)`, and `neg-lost-no-reset.cfg` is the rule switched off.

#### 1b. A write ordered before the deletion lands after it

The design stops writers first: once the volume is listed for deletion, a store refuses its chunk
writes, and the sweep starts only once every store acknowledged that listing. The model's `Write`
step ordered a version *and* stored it on a disk in one step. The code does not: the primary sends
a write to the other disks when it orders it, before its own copy is durable, and a disk's index
(the only thing a sweep scans) takes the write only once its log records are durable. The reviewer
split `Write` into an order step and a land step, and TLC printed:

1. A write of C is ordered, and is still on its way.
2. The volume is deleted.
3. d1, d2 and d3 each run a pass, find nothing and report swept.
4. The record is gone.
5. The write lands, live.

In the code this is a TCP retransmit: the packet carrying the write to one disk is lost and resent
a second later, after every pass ran.

**The fix.** A store acknowledges the listing only once every write of the volume it took before
is answered, committed or failed (`AckAfterWrites`); a disk sweeps only once its own store
acknowledged (`OwnAck`); and a store holding the listing refuses a failed write's copy that
reaches it late (`StraysRefused`). The model's `Write` is now two steps,
and three new negative configurations break the new rules one at a time
(`neg-ack-before-answered`, `neg-stray-landed`, `neg-pass-before-own-ack`).

#### 1c. A recovery copy taken before the loss lands after the new round

The fix round shipped, and the check of it asked the same question of the one atomic step left:
recovery. The model's `Sync` copied a chunk from one disk to another in one step. The fix for 1a
argued that the new round starts only once no member *takes* a copy from the lost disk. But a
recovery copy, like a write, enters the receiving disk's index only once it is durable. The checker
split `Sync` into take and land, and TLC broke the rule in two seconds:

1. A write puts C on d1, and it lands.
2. The volume is deleted.
3. d2 takes a recovery copy of C from d1; it is still on its way to d2's log.
4. d1 is declared lost, and every report is voided.
5. d2 and d3 run new passes, find nothing and report swept.
6. The record is gone.
7. The copy lands on d2, live.

**The fix.** A store acknowledges a listing only once every recovery copy of the volume's chunks it
took before is durable or failed, as well as every write (`AckAfterCopies`). The negative
configuration is `neg-copy-landed`.

**What it cost.** The configuration that checks the fix with late copies on two chunks took 2,475
seconds, four times the 600-second budget for a check that runs on every change. So it became
`deep-copylate.cfg`, run nightly, and `ci-copylate.cfg` checks the same rules on one chunk within
budget. That trade comes up again below.

**The lesson.** *An atomic step in a model hides the gap between deciding and landing.* "The
primary ordered the write", "the member took the copy" and "the store acknowledged the listing" are
decisions; the index a sweep scans sees only what landed. Each fix closed one gap and the next
review found the same gap in the next atomic step. Since then, a review of a model asks of every
step that moves data: is this one step in the code, or two?

### Case 2: the file a daemon crash freed under an open handle

> **In plain words.** On Linux a file you delete while a program still has it open stays alive
> until the program closes it; PostgreSQL relies on this for its temporary files. rock-solid keeps
> that promise across machines by counting opens per client. A simulated run found a sequence of
> two client crashes in which the cluster forgot one open and freed the file while the program
> still held it. The program's next read of the file's attributes said the file did not exist.

Some background. A rock-solid mount is served by a FUSE daemon: the kernel turns each system call
into a request (`OPEN`, `FLUSH`, `RELEASE` for the last close) and the daemon answers it. When the
daemon crashes or is upgraded, a successor takes over the same mount without the applications
noticing: it reads the predecessor's list of open file handles from a shared memory file and
adopts them ([daemon restart](09-rwx-filesystem-and-cache-coherence.md#daemon-restart-and-upgrade)).
Separately, the file's **owner** in the metadata store counts which sessions have each unlinked file
open, and frees the file once none does. A fenced session's opens are dropped from that count.

The adoption run, `TestTheMountsAdoptionRunKeepsItsInvariants` in `internal/fsclient`, crashes and
restarts daemons under a file workload and checks, among other rules, that at the end no daemon
holds a handle that no process holds. Seed 147 failed that check. Read from its trace:

1. Daemon 1 serves a mount under session 33. A process has unlinked file 258 and still holds it
   open.
2. The process closes its last handle; the daemon starts the `RELEASE`, whose last step tells the
   owner the open is gone.
3. Before that step, session 33 is fenced, and the daemon moves on to new sessions, 39 and then 40.
4. The daemon crashes. Its list of handles still names the `RELEASE`'s handle, marked as belonging
   to the current session.
5. The successor resumes session 40 and adopts the handle as an open under 40, an open the owner
   never counted.
6. A resent `OPEN` of 258 is answered from that handle.
7. The owner, seeing session 33 fenced and no other open, frees file 258.
8. The process's next `GETATTR` gets `ENOENT`: its open file is gone.

**The fix.** A handle is listed as fenced once the mount has left the session it arrived under, so
the successor adopts it fenced and answers nothing from it
(`TestAReleaseInHandAcrossASessionChangeIsListedFenced`). There is no model change: the commit says
`Model: none, the handle table a successor adopts is not modelled`. The sessions model checks the
protocol between daemons and owners; the handle table inside one daemon's crash is below it, which
is exactly why a seeded run had to find this.

**Then: would the run catch it again?** The project's rule is to revert each fix and check that the
run fails. With this fix reverted, none of the first 1,000 seeds failed. Seed 147 had been lucky:
the run crashed daemons at random moments, and the window here (a session change while a `RELEASE`
waits on its last step) is short enough that random crashes rarely fell inside it. The review of the same branch found the same
pattern with other fixes: reverted, one was caught only at seed 191 of 300, another not within 300.

So the run was changed to crash where the fixes matter. A daemon now also crashes within 3 ms:
one time in two that it takes a new session while a `RELEASE` waits, one time in eight that it
sends a metadata transaction while a `FLUSH`'s commit is in flight, one time in four that it
writes inside a file's committed size. With that **crash biasing**, each of the branch's fixes,
reverted, fails within the 150 seeds that run on every change: the fenced `RELEASE` at seed 63,
most others in the first three seeds. The one exception turned out to be belt and braces: without
it, the commit it guards fails its own check and simply runs again.

The same review found a second bug the run had excused. A file whose unsynced writes were lost in
the crash fails its next close with `EIO`, correctly, but that failing close skipped committing the
file's new modification time, so other machines kept serving stale cached pages of it. The run's
read invariant gave no credit to a close that failed, so it could not see this. The fix commits the
attributes first and then answers `EIO`
(`TestASuccessorCommitsALostFilesAttributesAtTheCloseThatFails`), and the invariant now credits a
failed close with the writes that did reach disk. Reverted, that fix fails at seed 1.

**The lesson.** A seeded run finds what its seeds reach, and a fix is guarded only if reverting it
fails a seed you run on every change. Measure that, by reverting, and when a fix survives its own
revert, bias the faults toward the window it guards. And read every invariant for what it
*excuses*: an exception written to silence a false alarm can hide a real bug.

### Case 3: bytes past the end of a file

> **In plain words.** A program can map a file into memory and write into the last page past the
> end of the file. Those bytes are not part of the file. If the program then makes the file longer,
> the new part should read as zeros. On a rock-solid mount it did not: the stray bytes showed up as
> file contents. Two reproducers written to look for this had found nothing, because both let go of
> the memory mapping before growing the file, and letting go was what cleaned the page.

Some background. Memory is managed in 4 KiB pages. If a file is 1,000 bytes long, mapping it
(`mmap` with `MAP_SHARED`) gives the program a whole page, and the program may write to bytes 1,000
to 4,095 of it. The kernel never writes those to the file. When the file later grows, by a
`pwrite` past the end or an `ftruncate`, applications expect the gap to read as zeros, and the
classic file stress tool, `fsx`, checks for it with its `-e` option.

rock-solid's POSIX suite, `scripts/posix.sh`, runs `pjdfstest`, `fsx` and `xfstests` over real
mounts. The roadmap held an open question the suite was meant to settle: the daemon does not ask
the kernel to drop cached pages when a file grows, so could a mapped page's stray bytes show
through? The review of the suite wrote a reproducer and saw no stray bytes in any of its runs. But it noticed why `fsx -e` could never have found them either: `fsx` maps the page,
writes past the end, then **unmaps** it before extending the file, and on a FUSE mount the unmap
writes the page back. The review's own reproducer did the same with a second mapping.
Neither test could fail.

The fix round wrote `scripts/posix-eof.c`, the `eof` suite, which keeps the dirtying mapping open
while the file is extended, three ways (`pwrite`, `ftruncate`, and `pwrite` from a second
descriptor), and then reads the gap by `pread` and by a fresh mapping. Before trusting it, it was
run where the answer is known both ways, in a Linux 7.0 virtual machine:

| Filesystem | Cases that read the stray bytes |
| --- | --- |
| tmpfs | all 1,218 |
| ext4 | none (ext4 zeroes the tail as the size grows) |

So the test can tell the two behaviours apart. On a rock-solid mount, on a hosted runner, 812 of the
1,218 cases read the stray bytes: the `pwrite` and `ftruncate` variants show them, as tmpfs does.
The second-descriptor variant reads zeros, because its open drops the page first.

**The state of it.** This one is not fixed yet; it is caught. The design now says what happens
([File frontend](../docs/design/file-frontend.md#file-frontend-rwx-filesystem), rule 1), the
roadmap keeps the open question, with invalidating the page on the extension as the candidate fix,
and `eof` is listed in `posix.sh` as an expected failure. Listed narrowly: a check of the fix round
found that the expected-failure entry also accepted `posix-eof` dying with its own error (exit 2,
an `mmap` that failed, before reading any gap). A mount that broke shared mappings outright would
have turned the suite green. It now accepts only exit 1, "showed the bytes".

**The lesson.** A test that shows nothing has to be shown to discriminate: run it where the answer
is known to be yes and where it is known to be no. And an expected failure must be as narrow as the
thing it expects; otherwise it is a hole the next regression walks through.

### Case 4: the removed voter that froze its group

> **In plain words.** Metadata lives in small Raft groups: three voters that elect a leader by
> majority. Replacing a dead voter is routine. The usual behaviour of a voter that learns it was
> removed is to stop taking part. TLC found a sequence, with one more failure at a bad moment, in
> which that usual behaviour leaves the group unable to elect a leader ever again. Nothing is
> lost, but every file whose metadata that group holds can no longer be created, renamed or grown.

Two Raft facts are enough to follow it ([post 08](08-the-metastore.md) has the rest):

- **A voter refuses its vote to a candidate whose log is older than its own.** If my last entry is
  from term 3 and yours from term 2, you do not get my vote. This is what keeps committed entries
  from being lost.
- **Replacing a voter goes through a joint configuration.** To swap c for d in {a, b, c}, the group
  first runs under both sets at once: every decision needs a majority of {a, b, c} *and* of
  {a, b, d}. A second entry, the leave, ends the joint phase.

The voter replacement spec is [`models/voters/voters.tla`](../models/voters/voters.tla). With the
removed replica applying its removal and going quiet, `neg-removed-applies-removal.cfg` breaks the
liveness property `NewLeader`:

1. c is leader in term 2, and commits the leave on b and d. a lags behind.
2. c applies its own removal and stops campaigning (it still answers vote requests).
3. b wins term 3 before applying the leave, appends one entry of term 3 to c only, and dies for good.
4. a and d have applied only the joint configuration, so to win they need a majority of {a, b, c}
   as well, which with b dead means c's vote.
5. c's log ends in term 3, newer than theirs, so c refuses them both. c itself never campaigns.
6. Nobody can ever win. The group has no leader, forever.

**The fix.** A removed replica never applies its own removal: it stays a voter of the joint
configuration, campaigning, voting and even leading, and hands leadership to a new voter, until
every voter of the plan reports it applied the leave; then its node deletes it
([Metastore storage and Raft](../docs/design/metastore-raft.md#metastore-storage-and-raft)). It
needs no patch to etcd-raft, the Raft library rock-solid uses. The Go plant is
`raftshard.appliesRemoval`, and `TestARemovedVoterThatHoldsTheOutgoingHalfsNewestEntryLeadsAndHandsOff` shows that a
cut-off replica that applies its removal leaves no leader.

**The lesson.** "Usual behaviour" in a library is a choice made for its common case. A model
checks it for yours, including liveness: a group that can never elect a leader corrupts nothing, so
no data invariant notices it, and only a liveness property does.

### Case 5: the fix that was not needed

> **In plain words.** Sometimes the answer TLC gives is "this is fine". That is the result you
> want, but only if you can show the checker actually reached the dangerous situation. Otherwise
> "fine" may just mean "never looked".

The metadata router holds a transaction through a leader election and resends it on its own timer.
So a file-size update a client sent just before its lease ran out could commit *after* the cluster
saw that client's fence acknowledged and stopped waiting for it. The purge model,
[`models/purge/purge.tla`](../models/purge/purge.tla), had assumed a fence drops every write in
flight, transactions included. Modelled honestly, with the transaction kept in flight past the
fence, it found no violation: a size update checks the attributes it was built on, so one built
before a truncate fails, and one built after waits for the truncate's purge.

Two throwaway invariants made that answer trustworthy. "No late size commit with a stale check"
and "no late size commit with a passing check" both failed at once, so the new `ci-fence`
configuration does reach the late commit. And skipping the attribute check for fenced clients alone
broke `NeverDeletesNewer` in seven seconds. So the attribute check is what protects, the router's
resend stays, and no new refusal was added to the code.

**The lesson.** A clean run is evidence only next to a reachability check: write the invariant that
says "this dangerous state never happens", watch TLC break it, then delete it.

## Does the code walk the spec's steps? Trace conformance

> **In plain words.** Everything so far checks the design. But a correct design does not protect
> anyone if the code quietly does something else. So the simulator's runs of the real Go code write
> down each protocol step they take, and TLC replays that list against the spec: at each line, is
> this a step the spec allows from the state before it, and does it leave the state the code
> reported? The model is taken as right; the question is whether the code walks its steps.

### How it works

A simulated run records each protocol step as a fixed-field record from `internal/trace`. A small
tool turns the run's records into a TLA+ data module and decides nothing else: `tools/tracedata`
for the epoch change model, `tools/leasedata` for its lease half and `tools/votersdata` for the
voter replacement model. A hand-written trace spec (`models/epoch/trace_epoch.tla`,
`models/epoch/trace_lease.tla`, `models/voters/trace_voters.tla`) wraps the unchanged spec, takes
each line as the action it names, and passes when it reaches the last line with every invariant
intact. `scripts/conform.sh` runs the traces; the rules are in
[Protocol models](../docs/design/protocol-models.md#protocol-models).

It holds only when three things hold, the same three as for the models themselves:

- **Every trace passes.**
- **Traces can fail.** Each Go plant of the model gate's table is run in the traced simulation, and
  the trace must be rejected at the line where the planted behaviour shows.
- **Traces cover the spec.** Every action of the spec shows up in some trace; any that does not is
  listed with its reason.

When a trace fails, the failure is a **discrepancy**, and it is settled, never tolerated, in one of
two places.

**Settled in the code.** One seed of `TestConformSweepSeeds` (in `internal/chunkstore`) stopped at
line 346: a primary's reply to its peers claimed it held a newer version of a chunk, while its own
disk still listed that chunk as needing recovery. No sequence of spec steps reaches that
state. The cause was the case 1 pattern again: the primary's own recovery copy of the chunk was
durable but not yet in its index, and the reply counted it anyway. The code now reports nothing of
such a copy until it is in the index, and `TestAPrimarysGatedRecoveryCopyRaisesNoVersion` fails
without the fix.

**Settled in the spec.** etcd-raft can abort a leadership transfer, after which the old leader
leads on in the same term; the epoch spec's transfer never aborted, so the code had a step the spec
lacked. The spec gained it, with the rule that a leader whose transfer aborted leaves its term
before serving reads from its lease again; its negative, `neg-abort-keeps-term`, breaks
`OneLeaseholder` in two seconds (a late transfer message elects a second leader beside it), and its
plant `raftshard.abortKeepsTerm` is caught by `TestALateMsgTimeoutNowElectsNoSecondLeaseReader`.
Patching a spec like this keeps the protocol; it fills in a detail the first version left out, and
the patched spec passes its checks before it merges.

The rule against cheating is strict: no trace line is dropped to make a trace pass, and the
mapping's judgement calls sit in named functions in the tools, each with its reason beside it.

## What it costs and what it doesn't catch

> **In plain words.** Model checking is paid for in machine time, which caps how big a cluster a
> check can try, and in the care it takes to keep a model honest. And a model only checks what it
> describes: everything it takes as given, and everything below it, is the simulator's and the
> real-hardware tests' job.

### Budgets

Every configuration has a time budget, measured on the project's M4 Pro:

| Kind | Budget | When it runs |
| --- | --- | --- |
| `ci` and `neg` | 600 s (2,000 s on a GitHub runner) | Every change, in the gate |
| `deep` | 8,100 s (19,800 s on a GitHub runner) | Nightly |
| `heavy` | past `deep`'s budget | At milestones, on the M4 Pro, never in CI |

A budget forces choices like the one in case 1c: when a fix's full check takes 2,475 seconds, the
per-change check shrinks to one chunk and the two-chunk version moves to `deep`. The danger is
obvious: a bug that needs two chunks is caught a night later instead of before the merge. The
answer has been to keep the shape of every rule in `ci` (every rule's negative still runs on every
change) and move only size to `deep`.

Conformance is heavier still. A seeded epoch trace can take 400 seconds of one core and 2 GB of
memory, so it runs in the gate only for changes to the protocol's code, 40 seeds per model, and
nightly over a moving window of 500 seeds on a separate machine.

### What the models leave out

- **What a model takes as given.** The volume deletion model takes placement groups, peering and
  the fence as given: the epoch and purge models check those. A bug in how the two meet, such as a
  disk that leaves a PG while a recovery copy to it is in flight, is outside both. The check of
  case 1's fix said so and left it as an open follow-up rather than claim it covered.
- **What is below the protocol.** The handle table a successor adopts (case 2), modification times
  and `EIO` codes are not modelled. Commits that change such code say so in a `Model: none, <reason>`
  line, which the model gate requires, so the decision is written down and reviewable.
- **What is outside the program.** No model knows how the Linux page cache treats a mapped page
  past the end of a file (case 3). The POSIX suites, kernel recordings and real-hardware runs exist
  for that.
- **Rules not yet planted.** About twenty rows of `model-rules.tsv` are `open`: the model checks the rule,
  but no Go plant shows the code's tests notice it missing yet. The voldel rules of case 1 are among
  them; each names the unticked checklist item that owes its plant, and the item cannot be ticked
  until it has one.
- **Small instances.** Three disks, two chunks, one crash. A bug that needs four disks to go wrong
  at once would get past every configuration that fits the budget.

## The lessons, in one place

- **An atomic step hides the gap between deciding and landing.** Ask of every model step that moves
  data whether the code does it in one step or two. Cases 1a to 1c and the line-346 discrepancy are
  all this.
- **A check that cannot fail proves nothing.** Every rule gets a negative configuration and a plant;
  every new test gets run where the answer is known both ways (case 3); every clean TLC run gets a
  reachability check (case 5).
- **Revert the fix and see the run fail.** If it does not within the seeds run on every change,
  bias the faults toward the window the fix guards (case 2).
- **Read invariants for what they excuse.** An exception added for a false alarm can hide a real
  bug (case 2's failed close).
- **Check liveness, not just safety.** A group that never elects a leader corrupts nothing, and no
  data invariant notices (case 4).
- **Settle every discrepancy.** Either the code is wrong or the spec missed a detail; both happen,
  and both get fixed before the merge.

## Further reading

- The testing approach as a whole: [Testing for trust](12-testing-for-trust.md).
- Design: [Protocol models](../docs/design/protocol-models.md#protocol-models), [Freeing
  space](../docs/design/freeing-space.md#freeing-space), [Metastore storage and
  Raft](../docs/design/metastore-raft.md#metastore-storage-and-raft), [File
  frontend](../docs/design/file-frontend.md#file-frontend-rwx-filesystem).
- Models: [`models/`](../models/), the rule table
  [`scripts/model-rules.tsv`](../scripts/model-rules.tsv) and the conformance tools under
  [`tools/`](../tools/).
- The [protocol models study](../studies/protocol-models/README.md) for how Amazon, MongoDB and
  CockroachDB use the same methods.
- Terms: the [glossary's testing section](../docs/glossary.md#testing).
