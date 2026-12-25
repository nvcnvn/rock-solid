READY: a real bug of the disk log and a gap in a test's control plane, each with a scripted test that failed before its fix; all checks below pass.

Branch cloud/rotstuck337, on cloud/base-batch1225l. No note in the mailbox (looked three times).

## The three seeds of #337

| Seed (first) | On the base | Cause | Now |
| --- | --- | --- | --- |
| 429554276063 (429554275800) | fails so still: PGs {1 0} {1 1} do not settle | the test's control plane | passes |
| 429614606233 (429614606200) | passes, by another schedule: I replayed its commit 7d0285cb1, where it hangs from the same cause | the test's control plane | passes |
| 858993465801 (858993465800) | fails otherwise: "no two members hold different data under one version" | a bug of the disk log | passes |

## Why the groups did not settle: the test's fault

A disk whose log cannot be opened is formatted again and comes back under a new disk ID (5 became 6). The test's stand-in control plane noted
that, but made a new table only when a replica asked for an interval or reported one. Here the disk was formatted while its PGs peered. The primary
waits for the answer of disk 5, up in its table, which no node serves; no replica has anything to ask. It never ends: with 10,000,000 steps in place
of 1,000,000 (52 hours of simulated time) the seed still waits.

The real control plane acts on the heartbeat that names the new log. `TestAMemberFormattedWhileItsPGPeersIsReplaced` plays the case on both: without
the change it hangs on the stand-in and passes on the real one. The stand-in now makes a table 1 s, a heartbeat, after the format.

## What seed 858993465801 found: a real bug

The header of the last acknowledged log record rots, and a power cut lands the header of the round in flight behind it but not its data. Replay passed
the rotted record as lost, on the word of the torn round's header, and then took the torn round as whole without checking that its data landed. The
disk tells the other members that it holds a write it never had. In the seed, disk 4 held zeros where disks 2 and 3 held the client's bytes. The block
fails its checksum, so a read of it answers EIO, not zeros (read in the code, not run). The harm is a copy that counts and is not there, until the scrub
fetches it from another disk.

Now such a round is dropped with its writes in doubt, as behind a sound record. `TestATornRoundBehindALostRecordIsNotReplayed` (data in the log and in a
chunk slot, over three starts) fails without the fix; `TestAWholeRoundBehindALostRecordIsReplayed` holds that a round whose data landed is kept.

## Findings

- internal/disklog/recovery_held.go:28 (run): `unsure` asked only of the record next in number, never of one behind records that pass as lost.
- internal/disklog/recovery_tail.go:37 (run): `take` passed no loss before a torn record; with the first fix alone recovery would refuse the disk (read).
- internal/disklog/recovery_tail.go, `markProof` (read): it would have listed the torn round's writes in doubt twice.
- Siblings (read): a torn blob record behind a lost one already ends the log; segments read in full replay no record. Nothing else to fix.
- internal/disklog's random test of rot and power cuts, `TestRotAndPowerCutsAreToldApart`, did not find this bug. I did not extend it.

## Checks

| Check | Result | Time |
| --- | --- | --- |
| scripts/lint.sh, MODEL_GATE_BASE at the base | passes | |
| TestRotAmongFaultsIsRepairedOrTrulyLost, 2,000 fresh seeds from 2313192800 | no failure | 623 s |
| TestRotAmongFaultsOnSlotDisksIsRepairedOrTrulyLost, 500 fresh seeds from 1684026300 | no failure | 53 min |
| 29 other seeded tests of disklog, chunkstore and raftshard, 100 fresh seeds each from 2544778500 | no failure | 682 s |
| internal/chunkstore whole | passes | 1006 s |
| internal/disklog whole | passes | 284 s |
| the 13 other packages that import either | pass | 1013 s |
| scripts/fault-cost.sh | passes, baseline unchanged | 30 s |
| epoch conformance, seeds 0 to 39 and 10 from 2009814900, with the scripted traces: 87 traces | all pass | 2016 s |

The slot-disk seeds took two runs: the first hit the 30 minutes limit of a process (about 20 s a seed), with no seed failing, and a second with no limit ran
the 206 seeds it had not finished.

## Not checked

- TLC's `ci` configurations: no protocol step changed. Conformance of the other models: none is touched (a run over all of them was stopped early).
- scripts/pathcost.sh --check: recovery is not on the data path.
- How often fresh seeds fail on the base: not measured, so 0 of 2,500 here is not compared with a rate.

## Other branches

cloud/lostfix5-* (a lost record stays lost, #405) also changes disklog's recovery and docs/design/disk-recovery.md, and has the same `unsure` as the base, so it
needs this fix too. A trial merge of cloud/lostfix5-e conflicts, in recovery.go and disk-recovery.md among others; that branch stands on another base, so
most of it is not from this change.

## Left

Nothing of the brief. The commit of the test's control plane says "Fixes #337"; the other seeds listed there were told apart in its comments.
