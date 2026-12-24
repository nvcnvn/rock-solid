# Triage of the sweep's reports, storage part

Issues #408, #364, #391, #329, #330, #331, all in `internal/chunkstore`. Base: origin/main 09947567.

| Issue | Test | Seed at its commit | Seed on main | 2,000 fresh seeds on main | Class | State |
| --- | --- | --- | --- | --- | --- | --- |
| #408, seed 1073767754698 | TestNoPGServesReadsFromTwoPrimaries | fails | fails | none fails | **product**: a write applied twice, over an acknowledged one | fixed here |
| #408, seed 1074198906333 | the same | fails | passes: 88089bf4 moved its schedule, no cure | the same run | false alarm of the source check | fixed here |
| #364, 4 seeds | TestALeftMemberDownAtItsMovesEndKeepsAcknowledgedWritesOnTheRealGroup | all fail | all pass | none fails | **product**: a pause of more than 5 s when a PG changes its primary | cured by 88089bf4: close it |
| #331 | TestPeeringKeepsAcknowledgedWritesAcrossPrimaries | fails | passes | none fails | **product**: the same copy sent for ever to a disk with no room | cured by 53c751ad: close it |
| #330 | TestPeeringKeepsAcknowledgedWritesAcrossPrimariesAtMinLiveOne | fails | passes | none fails | the same cause as #331 | cured by 53c751ad: close it |
| #391, 2 seeds | TestGiveUpsUnderFaultsLoseOnlyWhatIsLost | fail | fail | 3 fail, all this cause, and pass here | false alarm of the run's last check | fixed here |
| #329 | TestRestartsKeepTheHeldWritesOfPGsDecidedApart | fails | fails | only the issue's own seed fails | false alarm: writes a full disk refused, counted as stored | fixed here |

The seeds that fail on main fail the same way on 7d0285cb1 (the five peering fixes at the gate), and those that pass on main pass there. Nothing here is based on it.
"2,000 fresh seeds" start at the round number below the issue's first seed, so they include that seed.

## The causes

**#408, a write applied twice (product).** On a nearly full disk, a primary logs a client's write as two records: who sent it, and the
data. The data's record finds no free segment and fails at once; the other is still on its way to the disk. The primary heard of
the failure only when both had resolved. In between it ordered the chunk's next write and logged it. It then held version 2.2 without the
2.1 below it, said it was whole at 2.2, and the next peering believed it and made it primary. It did not know the request that
made 2.1, so the client's resend was applied again, as 4.1. What a user would see: bytes acknowledged between the two come back as
they were before, if both writes cover them. In the seed they do not overlap; the history check sees the double application itself.
A member's store has refused writes past a failed one since long ago; now the primary's does too.
The spec forbids the step: `OwnFail` in `models/epoch` ends the interval as the record fails, and `neg-order-past-failed` is this bug.
No conformance check saw it since this run writes no trace (phase-4's open item on untraced protocols).

**#408, the source check (test).** The check asks whether any disk of the PG still has a chunk that the primary calls unfound. It counted
only disks whose index mapped the acknowledged version at the moment of the OK. A primary cut off then holds it logged, not mapped, and
was never counted, though it served the version later. With the correction the seed passes at the commit it was found on.

**#364 (product, cured).** A disk that no longer led a PG did not say so, and the members waited for its 4 s read lease to end before
they answered the new primary. With the slow clocks of these runs that is more than the 5 s the check allows. The PG was slow, not
stuck: with 20 s allowed, all four seeds pass at their own commits. 88089bf4 has the old primary tell the members. All four bisects end there.

**#330, #331 (product, cured).** Disk 3 is a small one with no segment free outside its reserve. It refused a copy, and the primary sent
the same copy again, for 2,200 s, so the PGs never settled. 53c751ad stops that. The bisects name 32fcdc30 instead, which only lets the
simulated disks merge their indexes and so frees some room. To tell the two apart I ran both seeds with merges off: they fail at 11000d81, the commit before
53c751ad, and pass at 53c751ad.

**#391 (test).** Both disks of the PG's last active interval were declared lost. No disk left can say what they acknowledged, so the PG waits
for an operator's give-up: that is the design. The run asked the PG to serve and never played that operator. It does now, only for a PG
stopped for this reason, and the leader has to accept it.

**#329 (test).** The run's 24 MB disk was full and refused three writes; the run did not look at the answers. The disk was full as the run left a
recovery copy without an outcome while 15 MB were written behind it. Now peering decides the PGs before that, and a refused write fails the run by name.

## The commits

- `chunkstore: a primary orders no write of a chunk past one its own disk is failing` (#408), scripted test TestAPrimarysDiskIsNotWholePastAVersionItFailed.
- `chunkstore tests: the give-up run gives up a PG whose last members are all lost ...` (fixes #391), TestAPGWhoseMembersAreAllLostServesOnceGivenUp.
- `chunkstore tests: the held writes' restart run keeps its disk from filling ...` (fixes #329).
- `chunkstore tests: the source check counts a former primary ...` (fixes #408), TestTheSourceCheckCountsAFormerPrimaryThatHeldAnAcknowledgedWriteUnmapped.
- `chunkstore tests: a primary's report after a failed write expects the next write refused` (#408).
- `chunkstore: the two rules against writes past a failed version are one function`: lint's size limit on store.go. It belongs into the first commit; I had pushed that one already and may not force. Squash it if you like.

Each scripted test failed before its fix and passes after it. For #391 the test has both halves in it: without the give-up the check still fails.

## What is left

- Worth a look, not investigated: in the #329 run, once the disk was wholly full, a peering decision was refused for room as well. Only a decision frees
  what an undecided copy holds back. In a cluster a member that does not answer ends the interval long before a disk fills, so I know of no way there.
- #408's run and #391's leave no trace, so no model checks them.
- The fix also changes one older test, TestAPrimaryReportsItsGatedWrites: it ordered a write past a failed one, which the store now refuses.

## Checks, on the tip

- `scripts/lint.sh` with MODEL_GATE_BASE=origin/main: every check passed (govulncheck skipped, its host is not reachable here).
- Whole packages, all ok: chunkstore, chunkstore/storetest, node, fsclient, meta, ops, frontend/fuse, driver/uring, loop/looptest, cmd/rock-solid.
  chunkstore ran on the last code commit. The others ran before the last one, which changes a chunkstore test only.
- Seeds, none failed: 1,000 of TestNoPGServesReadsFromTwoPrimaries (500 around each of the issue's seeds), 1,000 of TestRestartsKeepTheHeldWritesOfPGsDecidedApart,
  200 of TestGiveUpsUnderFaultsLoseOnlyWhatIsLost (100 around each of the issue's seeds) and its two new failing seeds, 429555880113 and 429555880115.
- `scripts/fault-cost.sh`: no number out of its margin.
- No file under `models/` is touched, so no model ran.
- `scripts/seeds.sh` over the 51 seeded tests of chunkstore (and one of lsm it picked by name) at their per-commit seeds: 41,420 seeds, none failed. The other packages' lists were not run.
- The branch merges without a conflict onto 7d0285cb1 and onto main as of 2026-12-24 01:00 UTC, which holds it by now. On the merge with 7d0285cb1 the
  new and changed tests pass; nothing more was run there.
