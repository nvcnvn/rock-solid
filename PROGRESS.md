# checks-k, in progress (not to land)

Done, passed: lint (782 s, govulncheck skipped), looptest 75 s, raftshard 48 s, meta 216 s, ops 8 s, cmd/rock-solid 321 s,
disklog 841 s, the ten small importers 149 s. Running: fsclient, lsm, models ci. To come: fault-cost, chunkstore, node,
deep.cfg, conformance, 1,000 fresh seeds a test.

Found so far: one MINOR, as old as the base: a store whose index was rebuilt keeps waiting for a durable round, on a log
where nothing failed (internal/chunkstore/review_retry_test.go fails).
