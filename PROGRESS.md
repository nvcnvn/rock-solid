# Second review of #362: progress
- B1, run: a write refused for room never urges its chunk's recovery (`replica.go`, clientUpdate): no answer in 30 s; moving `urge` before the refusal fixes it.
- B2 candidate, run: a write of a new session refused for room asks for no session table (`replica_park.go`, parkSessions).
- Checks: lint PASSED (189 s), internal/driver/tcp PASSED (4 s); chunkstore runs.
