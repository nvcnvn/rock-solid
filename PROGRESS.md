# Second review of #362: progress
- B1, run: a write refused for room never urges its chunk's recovery (`replica.go`, clientUpdate): no answer in 30 s; moving `urge` before the refusal fixes it.
- B2, run: a write of a new session refused for room asks for no session table (`replica_park.go`, parkSessions); asking there too fixes it.
- B3, run: members' copies count against the clients' eighth (one counter in `core.Pool`): a slower disk's own clients' write waits a minute, and one client's slowest write takes 2 to 4 times as long; a counter per share gives both back.
- Fine, run: the driver's share after mixed failures; a place against a client that resends as the real one; small writers beside large.
- Checks: lint PASSED (189 s), internal/driver/tcp PASSED (4 s); chunkstore killed for memory by a test of the review's own beside it, to run again; the rest runs.
