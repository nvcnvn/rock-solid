---
name: seed-bug
description: Turn a bug that a seeded run (scripts/seeds.sh, a sweep, a found seed) found into a scripted regression test that checks outcomes, not paths. Use whenever a seed fails, a sweep files a bug, a found seed goes hollow (passes with its bug planted back), or a checklist item asks for a seed's bug to be scripted.
---

# From a failing seed to a scripted test

The bug is a **valid state and a valid event sequence that lead to an invalid state**, not the seed: any later change moves every seed's schedule. So the test is a script:
a valid state, a short valid sequence, an assertion that the state after it is valid. It never asserts which path the code took.

1. **Replay** the seed at the commit where it failed; the run is deterministic. `rock-solid debug` is the replay debugger.
2. **Slice.** An invariant that names its facts (a `sim.Facts` beside its error) prints the steps of the run's `sim.Tape` that those facts name, often 3 to 30; the failure is the last. Runs with a tape:
   - fsclient: the truncate run (`truncrun_test.go`), the lock run (`lockslice_test.go`);
   - chunkstore: the primary-change, epoch and rot runs (`tape_test.go`), the cleaner crash run (`storetape_test.go`);
   - meta: the open run (`opentape_test.go`).

   No facts yet: give the invariant some where it fails (`factsf`, `lockErrorf`). No tape: `sim.NewTape`, or `sim.NewTapeOn` without a scheduler; recording draws nothing, so seeds keep their schedules. Don't
   drop events and run again: that reshuffles every later random draw. Check that what remains is a sequence the protocol allows.
3. **Name it** in the system's terms, a line a step: "write 128 bytes; another node truncates to 0 and the purge runs; the FLUSH's size commit fails its check and the lease runs out; the mount takes its next
   session". That is the test's doc comment and the order of its code.
4. **Script it:** one test in the component's `_test.go`, named for the property (`TestASizeCommitBuiltOnceTheLeaseLapsedClaimsNoPurgedWrite`), through its harness, no mocks. A step of more than a
   few lines becomes a helper.
5. **Assert the outcome:** the broken invariant on the resulting state, with a message that says what went wrong: "the size grew to 128 over the purge of the truncate to 0". No internal path, step count
   or "a timer fired".
6. **Show once that it catches the bug:** it fails with the bug back (or before the fix) and passes after; say so in the commit message. Keep no permanent check of that.
7. The test lands in the fix's change, ahead of it.

A bug found by reading gets a test the same way, without the replay. A protocol corner case goes into the TLA+ spec too (`docs/design/protocol-models.md`).

## When the code moves on

- The test holds while its input is a valid state; once it is not, delete it with the reason in the commit.
- A found seed stays in its run's list as an input whose invariants must hold, with no plant. Whether it still reaches its bug is never a gate rule; a plant kept only to show that goes once the bug is scripted
  (phase-6-testing, "The fsclient found seeds' bugs are scripted tests").
