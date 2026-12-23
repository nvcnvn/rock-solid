# Triage of #489, #455, #442, #441, #423, #411, #389 and fsclient seed 102 (first table, work goes on)

"Own commit" is the issue's seeds at the issue's commit, "main" the same seeds at 09947567. The 2,000 fresh seeds of each test on main are still running.

| Issue | Test | Own commit | Main | Class so far |
| --- | --- | --- | --- | --- |
| #489 | TestMountsWriteBackUnderTheLeadersGrants | fails | fails | a file held open to the end of the run; not looked into yet |
| #455, seeds 163354059996 and 322130326426 | TestAuditorQuietOnAHaltedReplica | fail | fail | a false alarm of `rock-solid audit` itself (OneReader), not two nodes serving: at no step of either run do two disks hold a read lease of one placement group |
| #455, seed 322205095952 | the same | fails | fails | most likely a false alarm of the test: the leader cannot renew its lease with one voter halted and one just restarted |
| #442 | TestAnOrphanIsNeverFreedWhileALiveSessionHasItOpen | fails | fails; 2,000 fresh seeds: this seed only | not looked into yet |
| #441, all four seeds | TestStatusTellsTheTruthAcrossFaults | fail | fail | false alarms of the test, two causes |
| #423 | TestTheMountsRunKeepsItsInvariantsMovingDirectoriesAcrossEachOther | fails | passes, schedule only moved (63296b1e) | false alarm of the test: it lets a file's open overtake the close before it on one connection |
| #411 | TestNoSessionIsFencedWhileItsClientsLeaseRuns | fails | passes; 2,000 fresh seeds pass | cured by 3ddde589, a fix of the test |
| #389 | TestPurgersOnStorageNodesFreeUnlinkedAndTruncatedFiles | fails | passes, schedule only moved (88089bf4) | false alarm of the test: its 256 MiB disks read full while the leader counts a new session at a whole write-back buffer |
| none | TestAMountsHistoriesKeepTheirInvariantsWritingBack, seed 102 | - | fails | not looked into yet |
