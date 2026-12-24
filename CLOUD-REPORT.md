READY: a new connection no longer needs a buffer of the pool, on either side (#539). All checks passed.

# A new connection while the sender's buffer pool is full (#539)

Base: `cloud/base-batch1225h-2` (f8fd1e753). Two commits to land, fe1e156f4 and 58784da90; this report is dropped. No note was in the mailbox.

**Cause.** The first frame of a connection, the hello, was written into a pool buffer like any message. With the pool full, the side that dials closed at once and
lost the message behind the hello. The side that accepts kept its hello waiting, and the dialer sends nothing before it hears it.

## Per point

1. **The dial's hello: done.** It is 28 bytes on the Go heap, allocated once per connection and queued by the new `loop.QueueFirst` (`internal/loop/loop.go`). It goes through the loop's
   queue, as a socket that is still connecting takes no bytes. What follows waits as on a link that is up, and a recovery's image goes out from its reserve. The status reason `hello_not_queued` can no longer occur and is gone.
2. **The acceptor's hello: it needed the pool too, run.** `TestALoopWithItsPoolFullAnswersADial` failed on the base. Both sides now use the same `sayHello` (`internal/driver/tcp/driver.go`).
3. **Finding 4: written down, not changed.** `modularity.md` now says that only a dial whose frames wait for room closes after 8 s. One whose frames all found room stays open while the peer's kernel answers, and
   the peer takes the message once it goes on: `TestADialNotAnsweredKeepsItsMessageForAStalledPeer`, 100 s. Ending it would need a new wake-up in the loop, and only have the senders send again.

**Older builds, read:** the bytes and their order are the same, so they are spoken to as before. An older build keeps the fault on its own side until it is upgraded. Not run against one.

## Tests

- `internal/driver/tcp/hellopool_test.go` has the review's tests under new names. The first three fail on the base; the one on a stalled peer passes there too, as it states what already held.
- `TestAPeerWhoseHelloCannotBeAnsweredIsNotKept` used a full pool to keep the hello back, which can't happen now. `TestAPeerThatDialedInIsForgottenOnceItsHoldEnds` replaces it: a link closed
  after its answer was held for 8 s leaves no peer behind. The checklist names the new one.
- `TestADialFromAFullPoolStillHearsItsPeersHello`: only its comments changed.

## Checks

Fresh seeds from **472256323**, drawn here. Up to four processes side by side, one CPU each.

| Check | Result |
| --- | --- |
| `scripts/lint.sh`, `MODEL_GATE_BASE` at the base | PASSED, 148 s |
| `internal/driver/...`, `loop/...`, `ops`, `csi`, `frontend/...`, whole | PASSED, 185 s |
| `internal/driver/tcp` and `internal/loop` with `-race` | PASSED, before the commits, same code |
| `internal/node`, whole | PASSED, 967 s |
| `internal/chunkstore`, whole: its 1,215 tests, a process each | PASSED, 4,365 s of one CPU |
| `internal/chunkstore/storetest` | PASSED, 10 s |
| `internal/fsclient`, whole | PASSED, 1,095 s |
| `internal/meta`, `internal/lsm`, whole | PASSED, 581 s |
| `cmd/rock-solid`, whole | PASSED, 623 s |
| `scripts/fuse-review.sh kernel`, as root | PASSED, 439 s, no test skipped |
| 200 fresh seeds of each of the 11 seeded tests of `driver/tcp`, `loop/looptest`, `loop/nettest` | PASSED, 878 s |
| `BenchmarkSend`, `BenchmarkReceive` | 0 allocations per operation |

`internal/chunkstore` was first started as one process; I stopped that run, not finished, once the split one had passed every test.

## Not checked

- `scripts/pathcost.sh --check` and `scripts/fault-cost.sh`: no message or protocol step changes, and the simulator does not use this driver.
- The model `connect` was not run: its spec is unchanged, and it has no recordings. Its two plants' tests passed with the package.
- Fresh seeds of `node`, `fsclient`, `meta` and `chunkstore`: they run on the simulator's network, not on this driver. Their fixed seeds ran.
- How often a real cluster dials with its pool full.

## Left

Nothing of the brief. `docs/design/modularity.md` is about 200 bytes under its size limit, so another branch that adds to it may fail lint once joined. The brief names no other branch;
the base's bound on what a link carries needed no change.
