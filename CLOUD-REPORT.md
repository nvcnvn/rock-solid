# Does PostgreSQL still lose committed rows with all three fixes (issue #494)?

**Not in 38 rounds.** 19 runs, 581 kills of the daemon, 548 of which lost unsaved writes, 2.9 million commits seen: no
row lost, by none of the three ways nor a new one. If a round still lost rows as often as without a fix (1 in 10), 38
clean ones would have a chance of 2%. They exclude, at 95%, only a rate above about 1 round in 13.

**The price is availability.** 85 crash recoveries ended the server, each after a further kill during it, and only the
suite started it again. After a kill it took a median of 22 s until the next commit, with a kill every few seconds.

**The open window was not tested under a committing load**: whenever an fsync told of a data file's loss, commits had
already stopped. That no row was lost by it says little.

Base: 0e9d7b60f (the suite on the fixes, e6a746b8b) and the `suite:` commit below; PostgreSQL 16.16 (apt.postgresql.org is
not reachable, so not 18), Linux 6.18.44, 4 CPUs, 15 GB. No product code changed. Runs 3, 6, 9, 12, 15 and 18 ran with KILLS_STRACE=1.

## Runs

"That lost writes" counts kills whose adoption names more than 0 open files with writes lost. "Recoveries that ended the
server" counts postmasters that exited because their crash recovery failed. In `lapse` the daemon is away for 25 s
after each kill, by design. The checks compare sums, every commit pgbench saw, its history row, and run pg_amcheck.

| Run | Round | Phase | Kills | that lost writes | PANICs | EIO reads / sizes | Recoveries that ended the server | From a kill to the next commit, median (s) / longest time without one (s) | Commits | Result |
|---|---|---|---|---|---|---|---|---|---|---|
| 1 | 1 | server, twice | 0 | 0 | 0 | 0 / 0 | 0 | - | 39019 | 0 lost |
| 1 | 1 | daemon | 11 | 10 | 2 | 968 / 5807 | 2 | 15.3 / 41.4 | 8015 | 0 lost |
| 1 | 1 | lapse | 3 | 3 | 5 | 2 / 3 | 0 | 29.9 / 58.8 | 10274 | 0 lost |
| 1 | 1 | both | 1 | 1 | 0 | 0 / 0 | 0 | - | 15621 | 0 lost |
| 1 | 2 | server, twice | 0 | 0 | 0 | 0 / 0 | 0 | - | 43164 | 0 lost |
| 1 | 2 | daemon | 11 | 10 | 2 | 3089 / 11 | 1 | 18.1 / 41.4 | 6249 | 0 lost |
| 1 | 2 | lapse | 3 | 3 | 6 | 3 / 3 | 0 | 29.9 / 58.7 | 8074 | 0 lost |
| 1 | 2 | both | 1 | 1 | 0 | 0 / 0 | 0 | - | 15307 | 0 lost |
| 2 | 1 | server, twice | 0 | 0 | 0 | 0 / 0 | 0 | - | 34911 | 0 lost |
| 2 | 1 | daemon | 11 | 11 | 1 | 958 / 8215 | 3 | 17.6 / 38.8 | 4366 | 0 lost |
| 2 | 1 | lapse | 3 | 2 | 5 | 1 / 4 | 0 | 29.5 / 54.5 | 12339 | 0 lost |
| 2 | 1 | both | 1 | 1 | 0 | 0 / 0 | 0 | - | 15801 | 0 lost |
| 2 | 2 | server, twice | 0 | 0 | 0 | 0 / 0 | 0 | - | 42619 | 0 lost |
| 2 | 2 | daemon | 11 | 8 | 2 | 967 / 4770 | 3 | 21.1 / 41.1 | 7284 | 0 lost |
| 2 | 2 | lapse | 3 | 3 | 6 | 2 / 1 | 0 | 59.1 / 88.4 | 5927 | 0 lost |
| 2 | 2 | both | 1 | 1 | 0 | 0 / 0 | 0 | - | 14984 | 0 lost |
| 3 | 1 | server, twice | 0 | 0 | 0 | 0 / 0 | 0 | - | 29203 | 0 lost |
| 3 | 1 | daemon | 10 | 9 | 3 | 9 / 3522 | 3 | 9.4 / 31.0 | 3746 | 0 lost |
| 3 | 1 | lapse | 3 | 2 | 4 | 3 / 2 | 0 | 30.5 / 53.2 | 3674 | 0 lost |
| 3 | 1 | both | 1 | 1 | 0 | 0 / 0 | 0 | - | 11760 | 0 lost |
| 3 | 2 | server, twice | 0 | 0 | 0 | 0 / 0 | 0 | - | 35397 | 0 lost |
| 3 | 2 | daemon | 10 | 10 | 3 | 8 / 4240 | 0 | 28.2 / 54.5 | 7649 | 0 lost |
| 3 | 2 | lapse | 3 | 3 | 7 | 3 / 1 | 0 | 28.9 / 56.3 | 6099 | 0 lost |
| 3 | 2 | both | 1 | 1 | 0 | 0 / 0 | 0 | - | 13340 | 0 lost |
| 4 | 1 | server, twice | 0 | 0 | 0 | 0 / 0 | 0 | - | 45400 | 0 lost |
| 4 | 1 | daemon | 12 | 11 | 2 | 1081 / 4218 | 1 | 18.9 / 33.0 | 14674 | 0 lost |
| 4 | 1 | lapse | 3 | 3 | 6 | 3 / 2 | 0 | 26.8 / 27.9 | 13981 | 0 lost |
| 4 | 1 | both | 1 | 1 | 0 | 0 / 0 | 0 | - | 17526 | 0 lost |
| 4 | 2 | server, twice | 0 | 0 | 0 | 0 / 0 | 0 | - | 56127 | 0 lost |
| 4 | 2 | daemon | 11 | 9 | 9 | 20 / 13 | 0 | 3.6 / 6.3 | 42138 | 0 lost |
| 4 | 2 | lapse | 3 | 3 | 5 | 1 / 2 | 0 | 26.8 / 27.8 | 13789 | 0 lost |
| 4 | 2 | both | 1 | 1 | 0 | 0 / 0 | 0 | - | 17229 | 0 lost |
| 5 | 1 | server, twice | 0 | 0 | 0 | 0 / 0 | 0 | - | 40890 | 0 lost |
| 5 | 1 | daemon | 12 | 12 | 5 | 1009 / 4033 | 0 | 17.5 / 28.3 | 20723 | 0 lost |
| 5 | 1 | lapse | 3 | 3 | 7 | 2 / 4 | 0 | 28.7 / 56.3 | 13357 | 0 lost |
| 5 | 1 | both | 1 | 1 | 0 | 0 / 0 | 0 | - | 20301 | 0 lost |
| 5 | 2 | server, twice | 0 | 0 | 0 | 0 / 0 | 0 | - | 48128 | 0 lost |
| 5 | 2 | daemon | 12 | 12 | 2 | 1033 / 9105 | 0 | 29.2 / 54.2 | 10534 | 0 lost |
| 5 | 2 | lapse | 3 | 3 | 7 | 1 / 4 | 0 | 28.4 / 56.0 | 12022 | 0 lost |
| 5 | 2 | both | 1 | 1 | 0 | 0 / 0 | 0 | - | 18363 | 0 lost |
| 6 | 1 | server, twice | 0 | 0 | 0 | 0 / 0 | 0 | - | 34321 | 0 lost |
| 6 | 1 | daemon | 12 | 10 | 7 | 14 / 0 | 4 | 11.8 / 24.8 | 13796 | 0 lost |
| 6 | 1 | lapse | 3 | 3 | 5 | 2 / 1 | 0 | 30.5 / 59.7 | 5230 | 0 lost |
| 6 | 1 | both | 1 | 1 | 0 | 0 / 0 | 0 | - | 11663 | 0 lost |
| 6 | 2 | server, twice | 0 | 0 | 0 | 0 / 0 | 0 | - | 30038 | 0 lost |
| 6 | 2 | daemon | 12 | 11 | 6 | 7 / 0 | 4 | 37.5 / 66.3 | 4435 | 0 lost |
| 6 | 2 | lapse | 3 | 3 | 6 | 1 / 2 | 0 | 62.2 / 91.3 | 3787 | 0 lost |
| 6 | 2 | both | 1 | 1 | 0 | 0 / 0 | 0 | - | 9492 | 0 lost |
| 7 | 1 | server, twice | 0 | 0 | 0 | 0 / 0 | 0 | - | 30062 | 0 lost |
| 7 | 1 | daemon | 11 | 11 | 3 | 9 / 6659 | 0 | 17.3 / 28.2 | 12728 | 0 lost |
| 7 | 1 | lapse | 3 | 3 | 5 | 3 / 6 | 0 | 28.5 / 55.5 | 9259 | 0 lost |
| 7 | 1 | both | 1 | 1 | 0 | 0 / 0 | 0 | - | 15562 | 0 lost |
| 7 | 2 | server, twice | 0 | 0 | 0 | 0 / 0 | 0 | - | 44033 | 0 lost |
| 7 | 2 | daemon | 11 | 6 | 2 | 2 / 6804 | 0 | 30.0 / 54.2 | 5369 | 0 lost |
| 7 | 2 | lapse | 3 | 3 | 5 | 5 / 1 | 0 | 28.4 / 55.6 | 8879 | 0 lost |
| 7 | 2 | both | 1 | 1 | 0 | 0 / 0 | 0 | - | 16950 | 0 lost |
| 8 | 1 | server, twice | 0 | 0 | 0 | 0 / 0 | 0 | - | 39491 | 0 lost |
| 8 | 1 | daemon | 12 | 12 | 4 | 777 / 4 | 4 | 36.6 / 65.5 | 6311 | 0 lost |
| 8 | 1 | lapse | 3 | 3 | 5 | 1 / 3 | 0 | 58.7 / 86.3 | 7000 | 0 lost |
| 8 | 1 | both | 1 | 1 | 0 | 0 / 0 | 0 | - | 14655 | 0 lost |
| 8 | 2 | server, twice | 0 | 0 | 0 | 0 / 0 | 0 | - | 36825 | 0 lost |
| 8 | 2 | daemon | 12 | 12 | 2 | 11 / 3 | 10 | 36.3 / 65.1 | 8233 | 0 lost |
| 8 | 2 | lapse | 3 | 3 | 5 | 2 / 2 | 0 | 59.4 / 87.0 | 7019 | 0 lost |
| 8 | 2 | both | 1 | 1 | 0 | 0 / 0 | 0 | - | 12142 | 0 lost |
| 9 | 1 | server, twice | 0 | 0 | 0 | 0 / 0 | 0 | - | 31672 | 0 lost |
| 9 | 1 | daemon | 11 | 11 | 3 | 597 / 5 | 4 | 26.4 / 51.8 | 6231 | 0 lost |
| 9 | 1 | lapse | 3 | 3 | 6 | 4 / 0 | 0 | 30.5 / 58.7 | 6753 | 0 lost |
| 9 | 1 | both | 1 | 1 | 0 | 0 / 0 | 0 | - | 9883 | 0 lost |
| 9 | 2 | server, twice | 0 | 0 | 0 | 0 / 0 | 0 | - | 36585 | 0 lost |
| 9 | 2 | daemon | 11 | 11 | 2 | 603 / 3 | 5 | 34.6 / 60.1 | 5548 | 0 lost |
| 9 | 2 | lapse | 3 | 3 | 5 | 1 / 3 | 0 | 62.0 / 90.4 | 5493 | 0 lost |
| 9 | 2 | both | 1 | 1 | 0 | 0 / 0 | 0 | - | 11024 | 0 lost |
| 10 | 1 | server, twice | 0 | 0 | 0 | 0 / 0 | 0 | - | 41464 | 0 lost |
| 10 | 1 | daemon | 11 | 11 | 4 | 762 / 3565 | 0 | 13.3 / 26.8 | 24919 | 0 lost |
| 10 | 1 | lapse | 2 | 2 | 6 | 1 / 2 | 0 | 28.1 / 28.4 | 15314 | 0 lost |
| 10 | 1 | both | 1 | 1 | 0 | 0 / 0 | 0 | - | 17858 | 0 lost |
| 10 | 2 | server, twice | 0 | 0 | 0 | 0 / 0 | 0 | - | 53814 | 0 lost |
| 10 | 2 | daemon | 10 | 10 | 6 | 959 / 11 | 0 | 12.4 / 36.1 | 18784 | 0 lost |
| 10 | 2 | lapse | 2 | 2 | 3 | 2 / 3 | 0 | 45.9 / 61.3 | 9037 | 0 lost |
| 10 | 2 | both | 1 | 1 | 0 | 0 / 0 | 0 | - | 12763 | 0 lost |
| 11 | 1 | server, twice | 0 | 0 | 0 | 0 / 0 | 0 | - | 42223 | 0 lost |
| 11 | 1 | daemon | 10 | 10 | 2 | 9 / 7792 | 0 | 27.8 / 54.1 | 8301 | 0 lost |
| 11 | 1 | lapse | 3 | 3 | 7 | 3 / 3 | 0 | 27.9 / 55.6 | 14172 | 0 lost |
| 11 | 1 | both | 1 | 1 | 0 | 0 / 0 | 0 | - | 15646 | 0 lost |
| 11 | 2 | server, twice | 0 | 0 | 0 | 0 / 0 | 0 | - | 43604 | 0 lost |
| 11 | 2 | daemon | 10 | 10 | 2 | 2015 / 11 | 0 | 16.9 / 27.9 | 9779 | 0 lost |
| 11 | 2 | lapse | 3 | 2 | 6 | 4 / 1 | 0 | 28.4 / 54.2 | 14841 | 0 lost |
| 11 | 2 | both | 1 | 1 | 0 | 0 / 0 | 0 | - | 19514 | 0 lost |
| 12 | 1 | server, twice | 0 | 0 | 0 | 0 / 0 | 0 | - | 26240 | 0 lost |
| 12 | 1 | daemon | 11 | 11 | 3 | 4 / 4665 | 2 | 25.6 / 54.4 | 6941 | 0 lost |
| 12 | 1 | lapse | 3 | 3 | 7 | 1 / 2 | 0 | 59.1 / 88.4 | 5856 | 0 lost |
| 12 | 1 | both | 1 | 1 | 0 | 0 / 0 | 0 | - | 12970 | 0 lost |
| 12 | 2 | server, twice | 0 | 0 | 0 | 0 / 0 | 0 | - | 32155 | 0 lost |
| 12 | 2 | daemon | 11 | 5 | 2 | 3 / 3300 | 2 | 30.0 / 55.6 | 4970 | 0 lost |
| 12 | 2 | lapse | 3 | 3 | 7 | 0 / 0 | 0 | 58.6 / 87.9 | 4305 | 0 lost |
| 12 | 2 | both | 1 | 1 | 0 | 0 / 0 | 0 | - | 12658 | 0 lost |
| 13 | 1 | server, twice | 0 | 0 | 0 | 0 / 0 | 0 | - | 36698 | 0 lost |
| 13 | 1 | daemon | 12 | 12 | 3 | 10 / 7892 | 0 | 29.0 / 54.4 | 12384 | 0 lost |
| 13 | 1 | lapse | 3 | 3 | 5 | 5 / 1 | 0 | 27.9 / 27.9 | 12071 | 0 lost |
| 13 | 1 | both | 1 | 1 | 0 | 0 / 0 | 0 | - | 16433 | 0 lost |
| 13 | 2 | server, twice | 0 | 0 | 0 | 0 / 0 | 0 | - | 49723 | 0 lost |
| 13 | 2 | daemon | 12 | 12 | 4 | 809 / 5703 | 1 | 16.7 / 29.9 | 18740 | 0 lost |
| 13 | 2 | lapse | 3 | 3 | 7 | 4 / 2 | 0 | 27.9 / 28.4 | 14090 | 0 lost |
| 13 | 2 | both | 1 | 1 | 0 | 0 / 0 | 0 | - | 19412 | 0 lost |
| 14 | 1 | server, twice | 0 | 0 | 0 | 0 / 0 | 0 | - | 40158 | 0 lost |
| 14 | 1 | daemon | 11 | 11 | 2 | 7 / 13332 | 0 | 29.1 / 54.1 | 12920 | 0 lost |
| 14 | 1 | lapse | 3 | 3 | 7 | 2 / 3 | 0 | 27.9 / 27.9 | 16370 | 0 lost |
| 14 | 1 | both | 1 | 1 | 0 | 0 / 0 | 0 | - | 20355 | 0 lost |
| 14 | 2 | server, twice | 0 | 0 | 0 | 0 / 0 | 0 | - | 51673 | 0 lost |
| 14 | 2 | daemon | 11 | 10 | 6 | 1214 / 10 | 0 | 4.2 / 28.6 | 34128 | 0 lost |
| 14 | 2 | lapse | 3 | 2 | 6 | 1 / 1 | 0 | 27.2 / 53.2 | 15339 | 0 lost |
| 14 | 2 | both | 1 | 1 | 0 | 0 / 0 | 0 | - | 20381 | 0 lost |
| 15 | 1 | server, twice | 0 | 0 | 0 | 0 / 0 | 0 | - | 36835 | 0 lost |
| 15 | 1 | daemon | 12 | 12 | 2 | 10 / 0 | 10 | 34.6 / 63.6 | 7130 | 0 lost |
| 15 | 1 | lapse | 3 | 3 | 6 | 3 / 0 | 0 | 58.0 / 87.3 | 6495 | 0 lost |
| 15 | 1 | both | 1 | 1 | 0 | 0 / 0 | 0 | - | 13132 | 0 lost |
| 15 | 2 | server, twice | 0 | 0 | 0 | 0 / 0 | 0 | - | 38278 | 0 lost |
| 15 | 2 | daemon | 12 | 12 | 3 | 12 / 0 | 9 | 34.6 / 63.6 | 6930 | 0 lost |
| 15 | 2 | lapse | 3 | 3 | 6 | 3 / 0 | 0 | 58.1 / 87.4 | 6347 | 0 lost |
| 15 | 2 | both | 1 | 1 | 0 | 0 / 0 | 0 | - | 12663 | 0 lost |
| 16 | 1 | server, twice | 0 | 0 | 0 | 0 / 0 | 0 | - | 44012 | 0 lost |
| 16 | 1 | daemon | 12 | 11 | 3 | 714 / 9278 | 0 | 27.4 / 54.2 | 13222 | 0 lost |
| 16 | 1 | lapse | 2 | 2 | 5 | 3 / 4 | 0 | 28.1 / 28.9 | 11077 | 0 lost |
| 16 | 1 | both | 1 | 1 | 0 | 0 / 0 | 0 | - | 19277 | 0 lost |
| 16 | 2 | server, twice | 0 | 0 | 0 | 0 / 0 | 0 | - | 39821 | 0 lost |
| 16 | 2 | daemon | 12 | 11 | 7 | 443 / 12 | 3 | 6.0 / 19.1 | 26878 | 0 lost |
| 16 | 2 | lapse | 3 | 3 | 7 | 2 / 1 | 0 | 27.3 / 28.8 | 15180 | 0 lost |
| 16 | 2 | both | 1 | 1 | 0 | 0 / 0 | 0 | - | 21065 | 0 lost |
| 17 | 1 | server, twice | 0 | 0 | 0 | 0 / 0 | 0 | - | 31724 | 0 lost |
| 17 | 1 | daemon | 12 | 12 | 2 | 3 / 5874 | 1 | 27.5 / 55.7 | 3691 | 0 lost |
| 17 | 1 | lapse | 3 | 3 | 7 | 0 / 8 | 0 | 28.4 / 30.5 | 11108 | 0 lost |
| 17 | 1 | both | 1 | 1 | 0 | 0 / 0 | 0 | - | 13807 | 0 lost |
| 17 | 2 | server, twice | 0 | 0 | 0 | 0 / 0 | 0 | - | 42973 | 0 lost |
| 17 | 2 | daemon | 12 | 12 | 4 | 7 / 6392 | 0 | 27.3 / 55.5 | 15943 | 0 lost |
| 17 | 2 | lapse | 3 | 3 | 4 | 2 / 9 | 0 | 27.9 / 28.3 | 11713 | 0 lost |
| 17 | 2 | both | 1 | 1 | 0 | 0 / 0 | 0 | - | 14112 | 0 lost |
| 18 | 1 | server, twice | 0 | 0 | 0 | 0 / 0 | 0 | - | 27931 | 0 lost |
| 18 | 1 | daemon | 11 | 10 | 4 | 519 / 8 | 2 | 40.6 / 67.1 | 4878 | 0 lost |
| 18 | 1 | lapse | 3 | 3 | 5 | 1 / 1 | 0 | 62.4 / 90.3 | 4303 | 0 lost |
| 18 | 1 | both | 1 | 1 | 0 | 0 / 0 | 0 | - | 9635 | 0 lost |
| 18 | 2 | server, twice | 0 | 0 | 0 | 0 / 0 | 0 | - | 32641 | 0 lost |
| 18 | 2 | daemon | 11 | 11 | 2 | 520 / 5 | 5 | 35.0 / 61.5 | 6305 | 0 lost |
| 18 | 2 | lapse | 3 | 3 | 6 | 2 / 0 | 0 | 59.1 / 86.9 | 6008 | 0 lost |
| 18 | 2 | both | 1 | 1 | 0 | 0 / 0 | 0 | - | 12923 | 0 lost |
| 19 | 1 | server, twice | 0 | 0 | 0 | 0 / 0 | 0 | - | 36783 | 0 lost |
| 19 | 1 | daemon | 13 | 12 | 7 | 2406 / 10 | 0 | 10.5 / 31.0 | 21249 | 0 lost |
| 19 | 1 | lapse | 3 | 3 | 5 | 4 / 1 | 1 | 58.7 / 85.9 | 8614 | 0 lost |
| 19 | 1 | both | 1 | 1 | 0 | 0 / 0 | 0 | - | 16958 | 0 lost |
| 19 | 2 | server, twice | 0 | 0 | 0 | 0 / 0 | 0 | - | 52221 | 0 lost |
| 19 | 2 | daemon | 13 | 13 | 3 | 1680 / 6 | 5 | 39.1 / 66.3 | 8429 | 0 lost |
| 19 | 2 | lapse | 3 | 2 | 5 | 0 / 2 | 0 | 54.1 / 81.4 | 10394 | 0 lost |
| 19 | 2 | both | 1 | 1 | 0 | 0 / 0 | 0 | - | 19155 | 0 lost |

In all: 348 PANICs. No recovery on the other node failed, in 190 phases.

## Finding 1: a kill during a crash recovery ends the server

Also seen in `cloud/pg494b`. The recovery's first step syncs every file, which reports the losses so far. A kill after
that loses writes again, the recovery's next read of such a file fails with EIO, and the postmaster exits: "shutting down due to
startup process failure". All 85 had such a kill, and none failed without one
([each of them](pg494c/recoveries-ended.txt)). The next start succeeds unless another kill meets it: run 1, round 1 took
[three starts](pg494c/run1-round1-recovery-ended.txt), run 8, round 2 had [ten failed ones](pg494c/run8-round2-ten-recoveries.txt).
None needed more than a start. An installation whose service manager does not restart PostgreSQL stays down.

## Finding 2: no commit until the next checkpoint

Also seen in `cloud/pg494b`. When a kill lost writes of data files but not of the log, nothing panics at once. Every read
or size of those files fails with EIO, often new connections too, until the checkpointer's fsync panics.
The suite sets `checkpoint_timeout` to 30 s; PostgreSQL's default is 5 minutes, so there it could last that long (not measured).

| Phase | Kills measured | From a kill to the next commit: median | 90% within | longest |
|---|---|---|---|---|
| daemon | 424 | 22.0 s | 51.9 s | 68.5 s |
| lapse, 25 s of it the daemon's absence | 111 | 29.9 s | 85.9 s | 91.3 s |

Kills follow each other within 2 to 7 s, so one outage often spans several of them. These are not times for a single crash.

## The open window: after the fsync that tells, before the other backends end

| Measured by | PANICs | Median | Longest |
|---|---|---|---|
| the server's log, from the PANIC to "all server processes terminated" | 239 | 10 ms | 47 ms |
| strace, from the failed fsync's return to the last process's end, in 6 runs | 50 | 13 ms | 26 ms |

In the 50 traced windows no other process wrote to the file or to the log
([list](pg494c/windows-by-strace.txt)). But the load hardly tests it. Of the 75 PANICs by a data file's fsync, 32 came during a
recovery, with no client, and 43 more than 1 s after the last commit, as every transaction was failing by then
([list](pg494c/windows-by-log.txt)). Before 41 of those 43, backends were still meeting EIO within 0.1 s, so some were alive, but
none was committing. A load that touches many tables, some without a loss, would test it better.

## How PostgreSQL finds a file's end

By `lseek(SEEK_END)` alone. In 16.16's source `_mdnblocks` calls `FileSize`, which is `lseek(fd, 0, SEEK_END)`; no `fstat` or `stat`
gives a size used to place a block (`dbsize.c` only reports sizes, `twophase.c` reads its own state files). Under strace,
10 s of pgbench on a local disk made about 142,000 `lseek` calls on relation files and no `fstat` on any. PostgreSQL 18 was not checked.

## The late cases

`late-fsync`, `late-dsync`, `late-read` and `late-read-open` passed in every run, each after a write that was really lost.
`late-size` failed in every run, by its `fstat` half alone: `lseek` gives EIO, `fstat` 16384, which is what the fix's commit
says it does. The check wants neither to give the old size, so it contradicts the fix, and every run ends as FAILED by it.
It is left as it is: whoever owns the suite decides whether the check or `fstat` changes. Nothing else failed.

## Changes to the suite

- Every round's logs are kept, passed or failed.

No data check was changed.

## Evidence

In `pg494c/`: `runs-results.txt` (each run's results and counts), `run1.log` (one run's whole output), the files linked above, and the scripts that
read the kept logs: `table.py`, `recov.py`, `window.py`, `tell.py` (strace) and `exercised.py`.
