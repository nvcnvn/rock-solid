RUNNING: the fresh random round goes on; no failure so far

Drop this commit before landing. First seed drawn: 276130888 (fsclient, meta, node); conformance from 54029.
Passed so far: the three lock runs, 300 seeds each; the three TestACallOnANameIsDoneOnce... runs, 20,000 seeds each.
All other seeded runs of internal/fsclient: 300 seeds each, 26 tests in 68 minutes, no failure.
internal/node, 100 seeds each: the swarm run, the resumed process, the purgers and the adoptions pass; the rest runs. The conformance sweep will run on cloud/base-stack-e (9f6e50987), as the note of 09:05 asks.
