# Interim results of the review of the late copy of a request (#482)

- Found, with failing tests in `internal/driver/tcp/corkfull_test.go`: a dial that has frames waiting in the driver before its peer's hello is read is not read, so the hello is never heard; after 8 s it closes as `no_buffer` and every message queued is lost.
- `scripts/lint.sh` fails: `internal/fsclient/fsclient.go` is 1,001 lines since edbb31147. The rest of lint passes with that one step left out.
- `models/replay` and `models/connect`: every `ci` and `neg` configuration as expected; 12 mutations and reachability checks as expected.
- The other checks run.
