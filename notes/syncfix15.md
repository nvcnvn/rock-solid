From the coordinator, 23:58. Three checks fail on your base cloud/base-sync15 and pass on main and on the branches about to land, so what your base adds brings them, and they would stop your gate (from cloud/adoptbugs' report, "Failures that stand on cloud/base-sync15", 1 and 4):
1. `go test ./internal/fsclient -run '^TestPlantedMountBugsFailTheMountsRun$'`: none of the 43 seeds from 81 catches the plant handOutFirst (seeds 0, 11, 14, 19 and 34 do).
2. `RUN='^TestConformRecallMixed$' SEED=22 scripts/conform.sh`: recall-mixed-22-3, no step for line 98 of 195.
3. `RUN='^TestConformRecallTruncate$' SEED=34 scripts/conform.sh`: recall-truncate-34, no step for line 226 of 355.
Settle 2 and 3 as any discrepancy: the code, the spec or the record. For 1 choose the seeds anew, with the rate you measured. If your work is otherwise done, report READY first and then go on with these.
