RUNNING: every fix is in its commit; the last seeds, `internal/node`, the kernel tests and `scripts/fault-cost.sh` are still to finish.

# clientfix10: what review-client10 found (#482, #509), and the coordinator's note

The final form is this branch, `cloud/clientfix10-b`: 12 commits over `cloud/base-client8`, in place of `base-client10`. `cloud/clientfix10` holds the same code
but a commit message the model gate refuses, so it is not for landing. A note was in the mailbox; it is the first item below.

## For whoever stacks this

- **Take 9d5076bef out of `base-wait14` and of all that stands on it.** It taught the spec a size that is wrong for users (finding 3). Its two tests go too: they rest on the old size.
- `cloud/growpast-wait14-b` changes the same lines of `recall.tla`, `trace_recall.tla`, `conform_test.go` and `scripts/conform.sh`. `cloud/clientfix10-c` is a trial merge with the conflicts resolved, not for
  landing: there the recordings `recall-truncate-19-3`, `25-2` and `48-3`, each refused before, pass with all others of their seeds.
- `cloud/emptysettle` conflicts only in two lists (`model-rules.tsv`, the checklist).

## The note: a read that misses the end of its node's own write (seed 1149133001 with `-kept`)

**No truncate was involved, and the mark in the note's guess, the write's `ctime`, is not what was missing.** Run, with prints: the file was unlinked and freed. This run fences a session at once, with its lease still
running, which the control plane never does. The owner then freed the file under a daemon that still served it, and the entry the read found was the unlink's.
- The run's check of close-to-open already excuses a read of a file so freed; its check of a node's own writes did not. Now it does. The seed passes on keepfix12-c with these fixes, and so do that branch's 100 seeds from 1149132910.
- **It is not of `-kept`**, which only shifts the run.
- **A real fault beside it, fixed in the #509 commit:** a disk's answer is held once the session's lease ran out, but the answer to the look was not, nor one with the attributes. By then the session may be fenced and the file freed.
  A program then got a short read with no error. Now the read is held: it fails with EIO if the session was fenced, else it gives the bytes. Test: `TestAReadWhoseLookIsAnsweredPastItsLeaseIsHeld`, failing for either answer without its rule.
- **The order the note asked for cannot happen:** a write past a cut is answered only once the purge ran. `TestAWriteMadeAfterACutIsReadToItsEnd`, writing through and back, synced or not. A write sent before the node knew of the cut is cut
  with it, as designed.
- **The spec had nothing against a hidden read.** `models/purge` now has `ReadsOwnWrites`, and `neg-read-settle-hides` (plant `settleHides`) breaks it.

## Findings

| Finding | What was done | Held by |
| --- | --- | --- |
| 1 | One look for each READ | `TestAReadPastTheSizeEndsWhileAnotherNodeKeepsChangingTheFile` |
| 2 | Nothing here: `emptysettle` lets such an entry be read, so the existing check of its settle mark takes it | the review's test passes with that branch merged (run) |
| 3 | Fixed in the product and the spec, two commits of their own | `TestANodeShowsALowerCutAfterItsOwnTruncate`, `TruncateEndsClaim` |
| 4, 5 | The `it.late` case of `head` is gone: a copy waits behind its message, later messages still pass it | `internal/sim/latecopy_test.go` |

**Finding 1, where I disagree with the brief.** It asks for a test that fails when the second half of the condition is taken out. Taking it out *is* the fix, so the test fails when it is put back. What the second half seemed to guard,
that the next READ looks again after a cut that overtook a look, has its own test (`TestAReadAfterACutThatOvertookALookLooksAgain`).

**Finding 3: the size shown is wrong.** `guarantees.md` promises that a file closed on one node and opened on another shows what was done before the close, and lets only a file *kept open* lag, "until the file is opened again by path".
Here a program that opened the file after the other node's truncate was still given the old size. The node had no write to excuse it either: its own truncate had stored that size.
- The same happened after a truncate up, one to the size of the node's own writes, and an `fallocate` that grew the file. All are fixed and tested.
- The spec refuses the old behaviour in both ways: `neg-truncate-keeps-claim`, and three scripted recordings that `scripts/conform.sh plants recall` rejects.
- **Left, for you to decide:** a node whose writes no call has stored the size of still shows them over another node's lower truncate until its drain. The design wants that, but `guarantees.md` does not say so.

**Finding 5** falls with 4: with the case put back, both new tests of `latecopy_test.go` fail.

`Model: none` lines of the change: none says only that something is not modelled.

## Checks

Lint, the models and the recordings passed; the table follows with the last results.
