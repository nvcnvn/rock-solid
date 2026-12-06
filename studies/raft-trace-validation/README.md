# Validating raftshard's Raft traces against etcd-raft's published spec

**Status:** read from source, 2026-12-06, at main `47b870a2` and etcd-raft v3.6.0 (`f35a0221`). Verdict: not built. No code.

**Question:** [protocol-models](../protocol-models/README.md) found that modelled systems' bugs come from departures from stock
Raft, which `models/voters` covers. What stays unchecked is that our fork, `third_party/raft`, still runs stock Raft as raftshard
drives it. etcd-raft ships `tla/etcdraft.tla`, `tla/Traceetcdraft.tla` and `with_tla` trace points. Could raftshard's seeded
simulator runs emit traces that `Traceetcdraft` validates, at a cost of about a day?

## Verdict

No. Drift isn't the problem: our fork changes nothing the trace records. The problem is that etcd's spec doesn't model four
things raftshard does (below). Supporting them means extending etcd's spec with pre-vote, joint consensus, duplicate delivery
and a separate persist step. That is several days of spec work, and the result checks the code against our own extended spec,
not the published one. A run cut down to fit the spec (pre-vote off, no duplicates, no crashes, no replacements) would only
re-check upstream code paths the fork leaves untouched, which adds almost nothing.

## What holds today

- **Drift on traced paths is zero.** The fork is v3.6.0 plus two patches (`docs/tech-debts.md`, "etcd-raft fork"). `Config.Rand`
  changes only the election-timeout draw, and the ReadIndex fix (#397) changes the heartbeat `Context` and `readOnly`. Neither
  is in a trace or in the spec. Since the tag, upstream's `tla/` has one commit, `96b36c4`, a division-by-zero fix.
- **The trace points are already in the fork.** `third_party/raft/state_trace.go` builds under `-tags with_tla` and is called from
  12 places in `raft.go` and `rawnode.go`. `third_party/raft/tla/` holds both specs and upstream's `example.ndjson`, a 4,888-line
  trace. `Config.TraceLogger` exists in both builds, so raftshard could set a logger from its tests only. The simulator is
  single-threaded, so its traces come out in causal order and need none of upstream's timestamp sorting.

## The four blockers

1. **Pre-vote.** `raftConfig` in `internal/raftshard/shard.go` sets `PreVote: true`. `etcdraft.tla` has no pre-candidate state and
   no pre-vote messages, `state_trace.go` doesn't trace them, and `Traceetcdraft` checks every line's `role` against the model.
   So the first `Ready` a pre-candidate logs fails validation. A rejected `MsgPreVoteResp` also raises the receiver's term on a
   receive that leaves no trace line.
2. **Joint consensus.** raftshard swaps a caught-up learner for a dropped voter in one joint change (`ConfChangeV2`). The spec has
   no EnterJoint or LeaveJoint step: its membership actions require a configuration that isn't joint, and read only the first
   change of a `ChangeConf` line. `traceConfChangeEvent` logs only the incoming voters. So no replacement seed can be validated.
3. **Duplicate messages.** `faultSettings` in `sim_test.go` duplicates 1 message in 50. `TraceNext` has no `DuplicateMessage`,
   so the second receive finds no matching message in the bag.
4. **Persist timing.** The spec's `Ready` persists and sends in one step, at `acceptReady`. raftshard flushes later, in rounds,
   and sends only after the flush. A crash between `acceptReady` and the flush restarts with a shorter log than the spec's
   `durableState`. That is a false failure, which upstream lists as known issue 1 in `tla/README.md`.

## Cost

- **Trace size.** One raftshard seed (`simRunFor` 30 s simulated, a proposal every 10 ms tick, a heartbeat every 100 ms) logs
  roughly 30,000 trace lines or more. Upstream's README puts about 3,000 lines at a few minutes, growing non-linearly. Any
  validation would cut traces with `MAX_TRACE` or use runs of about 1 s.
- **TLC version.** `Traceetcdraft` doesn't run on our pinned TLC 1.7.4. Its `Json` and `IOUtils` modules come from
  CommunityModules, and every release of that jar from 2024-01 through 2026-12 (`202401052011`, `202402011833`,
  `202405171516`, `202409181925`, `202612012002`) references `tlc2/value/impl/KSubsetValue`, a class 1.7.4 lacks. TLC fails at
  startup with `NoClassDefFoundError`. Upstream's scripts use TLC's nightly build. Running it would need a TLC 1.8 pin, with a
  checksum as `scripts/models.sh` pins 1.7.4, and a tech-debts entry. The cost of validating the example trace wasn't measured,
  since the verdict doesn't depend on it.

## Smallest valuable step, if this comes back

Add pre-vote to `etcdraft.tla` and `Traceetcdraft.tla`: a pre-candidate state, the pre-vote request and response, and the rule
that pre-vote messages don't raise the receiver's term. Add the matching trace points (`becomePreCandidate` and the pre-vote
messages in `traceSendMessage` and `traceReceiveMessage`) as a fork patch. Then pass its `ci` run. That is about a day. Seeds
with no crashes, no duplicates and no replacements would then validate against upstream's spec plus that one patch. Joint
consensus and a separate persist step are each a further spec extension of their own.
