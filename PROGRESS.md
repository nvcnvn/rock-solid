# Second review of #362: progress
- B1, run: a write refused for room never urges its chunk's recovery (`replica.go`, clientUpdate): no answer in 30 s; moving `urge` before the refusal fixes it.
- B2, run: a write of a new session refused for room asks for no session table (`replica_park.go`, parkSessions); asking there too fixes it.
- B3, run: members' copies count against the clients' eighth (one counter in `core.Pool`): a slower disk's own clients' write waits a minute, and one client's slowest write takes 2 to 4 times as long; a counter per share gives both back.
- B4, run: while members' copies fill a slow disk's share, the read leases of the other primaries wait behind them on the same links: 79 of 200 of their reads refused, 0 without the share.
- Minor, run: under a pool of 32 MiB one whole-chunk write past the clients' share keeps out every copy, and loops full of each other's work stop for good; the pool is 64 MiB, but no check says so.
- Fine, run: the driver's share after mixed failures; a place against a client that resends as the real one; small writers beside large.
- New rules changed one at a time: 34 tried, 4 with no test that noticed so far, those run again on more tests.
- Checks: lint PASSED (189 s), internal/driver/tcp PASSED (4 s), internal/chunkstore PASSED alone (1,107 s; a first run was killed for memory by the review's own test beside it); every other check but the seeds PASSED, conform (1,456 s) and node (498 s) too.
- Done: B5, seed 207 of the chunk clients' run passes the check's 30 s; the result is in CLOUD-REPORT.md.
