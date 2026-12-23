# Triage of the sweep's reports, storage part: first table (work in progress)

| Issue | Test | Replay at its commit | The seed on main 09947567 | Class |
| --- | --- | --- | --- | --- |
| #408, seed 1073767754698 | TestNoPGServesReadsFromTwoPrimaries | fails | fails | product: a write applied twice, over an acknowledged one; fixed |
| #408, seed 1074198906333 | the same | fails | passes, only moved by 88089bf4 | false alarm of the source check; fixed |
| #364, four seeds | TestALeftMemberDownAtItsMovesEndKeepsAcknowledgedWritesOnTheRealGroup | all fail | all pass, cured by 88089bf4 | product: a pause of up to 5 s at a change of primary |
| #391, two seeds | TestGiveUpsUnderFaultsLoseOnlyWhatIsLost | fail | fail | false alarm: nobody gave up a PG whose last members were all lost; fixed |
| #331 | TestPeeringKeepsAcknowledgedWritesAcrossPrimaries | fails | passes, cured by 53c751ad | product: endless copies to a disk with no room |
| #330 | the same at min_live 1 | fails | passes, cured by 53c751ad | the same cause as #331 |
| #329 | TestRestartsKeepTheHeldWritesOfPGsDecidedApart | fails | fails | false alarm: writes a full disk refused counted as written; fixed |

The 2,000 fresh seeds of each test on main are still running.
