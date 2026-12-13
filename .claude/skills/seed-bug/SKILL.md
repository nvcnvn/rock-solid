---
name: seed-bug
description: Turn a bug that a seeded run (scripts/seeds.sh, a sweep, a found seed) found into a scripted regression test that checks outcomes, not paths. Use whenever a seed fails, a sweep files a bug, a found seed goes hollow (passes with its bug planted back), or a checklist item asks for a seed's bug to be scripted.
---

# From a failing seed to a scripted test

A seed finds a bug by luck: it is one schedule out of many that happened to drive the system into a bad state. The bug is the
**valid state and valid event sequence that lead to an invalid state**, not the seed. Any later change, a fix most of all, moves
every seed's schedule, so a test that needs a seed to keep reaching a path breaks for the wrong reason. The regression test is
therefore a script: a valid starting state, a short valid sequence of events, and an assertion that the resulting state is
valid. It never asserts which path the code took.

## Steps

1. **Replay.** The simulator is deterministic: the commit and the seed replay the run exactly. Record its events with the run's
   dump or the replay debugger (`rock-solid debug`), at the commit where it failed.
2. **Slice.** Most of the thousands of events don't matter. An invariant that names its facts (the inode, sizes, daemons and times,
   in a `sim.Facts` beside its error, as `truncGhost.facts` does for the truncate run) prints after its message the steps of the
   run's `sim.Tape` those facts name; the failure itself is the last step. These runs slice:
   - fsclient: the truncate run (`truncrun_test.go`) and the lock run (`lockslice_test.go`: an owner's requests and its node's
     restarts and sessions, the Txn and read answers left out).
   - chunkstore: the primary-change runs and their epoch checks, the rot runs (`tape_test.go`: a chunk's steps at the versions
     the failure names, each of its base fetches in one line, its PG's tables, decisions and activations, its member nodes'
     crashes, pauses, clock slews, drops and duplicates, `Scheduler.RecordFaults`), and the
     cleaner crash run (`storetape_test.go`: the cleaner's rests and passes, the log's stalls, checkpoints, NoSpace failures
     and the victim segment's falling live count).
   - meta: the open run (`opentape_test.go`: a session's start, re-registrations and their answers, its owners' waits, asks
     to re-register and to evict, its fence and acknowledgment; each replica's taking the group, lease and grace period's end;
     every replica's and the session's node's faults, from the evicting owner's grace period's start).
   If the invariant names no facts yet, give it some where it fails (`factsf`, `lockErrorf`) rather than cutting the run by
   hand; a run with no tape gets one from `sim.NewTape`, or `sim.NewTapeOn` with no scheduler. Recording draws nothing, so
   every seed keeps its schedule (the `TestTapeKeeps*` tests compare runs with the tape off and on). Dropping events and re-running doesn't work: a dropped event reshuffles every later random
   draw. What remains, often 3 to 30 steps, is the scenario; check it is a sequence the protocol allows.
3. **Name it.** Say the scenario in the system's own terms, one line per step: "write 128 bytes; another node truncates to 0 and
   the purge runs; the FLUSH's size commit fails its check and the lease runs out; the mount takes its next session". That list
   is the test's doc comment and the order of its code.
4. **Script it.** One test in the component's `_test.go`, named for the property (`TestASizeCommitBuiltOnceTheLeaseLapsedClaimsNoPurgedWrite`),
   driving the machine through its harness with events in, actions out, no mocks. Use the harness's step helpers, and add one
   when a step takes more than a few lines of plumbing, so the test reads like the list above.
5. **Assert the outcome.** Check the invariant the bug broke on the resulting state (the stored size, the acknowledged bytes, the
   vote), with a failure message that says what went wrong in those terms: "the size grew to 128 over the purge of the truncate to
   0". No assertion on an internal path, a count of steps, or that a timer fired.
6. **Show it catches the bug, once.** Run it with the bug planted back (or before the fix) and see it fail; run it after and see it
   pass. Say so in the commit message. Don't keep a permanent "fails with the plant" check in the test: that belongs to review.
7. **Before the fix.** Per CLAUDE.md the failing test lands in the same change as the fix, ahead of it.

## When the code moves on

- If a later change makes the sequence impossible (the system can no longer reach that state), the test still holds as long as
  its input is a valid state; when it no longer is, delete the test with the reason in the commit.
- A found seed that no longer reaches its bug is not a failure of the change that moved it. Found seeds stay in their runs'
  found-seed lists as inputs whose invariants must hold, with no plant; whether one still reaches its bug is never a gate
  rule. A plant kept only to show a found seed reaches its bug goes once its bug is scripted. phase-6-testing's item "The
  fsclient found seeds' bugs are scripted tests" maps each found seed to its scripted test.

## Not this skill

- A bug found by reading or by review gets a test the same way, without the replay.
- A protocol corner case goes into the TLA+ spec as well (`docs/design/protocol-models.md`); the scripted test is the Go side.
