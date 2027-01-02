## Go
- Run `scripts/lint.sh` before every commit: gofmt, go vet, the sans-IO analyzer, staticcheck,
  govulncheck, the dependency license check, the model gate, private values (`scripts/private-check.sh`), TLA+ lists out of line (`scripts/tla-lists.py`), a constant a TLC configuration leaves unset (`scripts/cfg-constants.sh`), file sizes, the path-triggered checks' paths (`scripts/dep-paths.sh`), the workflows' steps (`scripts/workflow-steps.sh`), what lands without a gate (`scripts/tidy.sh`), reads the gate's plan can't follow (`scripts/gate-plan.sh --unseen`), and the tests of
  model-gate, cfg-constants, sizes, dep-paths, the workflows' scripts, land, private-check, the daily tools, the plants analyzer, gate-branch's plan, conform's plant verdicts, the SQLite helper, the seeded runs' liveness registry and the operator
  pages (`cmd/rock-solid`'s docs tests) when the change touches what they read, in the gate too; `scripts/lint.sh --full` runs them all, nightly on main (`lint-full.yml`). Fix the code rather than
  suppressing a finding; when a `//lint:ignore` is right, give its reason.
- Build commands with `scripts/build.sh`, which writes to the ignored `bin/`; lint refuses a committed binary.
- Run `scripts/seeds.sh` before a change goes to review: every seeded test over its per-commit seeds.
  A failure prints the command that replays it.
- Everything but `cmd/` and `tools/` lives under `internal/`. Packages there are sans-IO, except
  `loop`, `driver/…`, `frontend/…`, `csi` and the test-only helper `testenv` (see `docs/design/modularity.md`).
- In a sans-IO package: no goroutine, channel, `select`, `sync` or `sync/atomic`; no clock, `os`,
  `net`, `syscall` or `unsafe`; no `range` over a map. Time comes from `ctx.Now` (`CLOCK_BOOTTIME`)
  and `ctx.Raw` (`CLOCK_MONOTONIC_RAW`), randomness from a seeded `math/rand/v2` source the machine
  owns. A time daemon can slew `ctx.Now` by up to 22.6%, so anything that must hold across nodes,
  such as a lease, is counted on both: a holder stops on whichever clock runs faster, a grantor waits
  for the slower ("Lease time" in `docs/design/epochs.md`). A corrupt message or failed disk is an event to
  handle; panic only on a broken invariant of the machine's own state. Protocol logic goes here,
  never in a frontend.
- On the data path, follow "Runtime in Go" in `docs/design/modularity.md`: one epoll loop per core on raw
  descriptors, never a goroutine per connection, `net.Conn`, channel, `select` or `time.Timer`; no allocation per operation; bulk data pointer-free and off the Go
  heap; I/O buffers as pool handles; hand-written encodings. Off the data path, write ordinary Go.
- Tests feed events and assert on actions, with no mocks. Fuzz every decoder. Register new
  invariants with the simulator in the same change, and turn a seed that finds a bug into a
  scripted regression test before the fix: a valid state and event sequence in, the invariant
  checked on the state out, never a path or a seed (the `seed-bug` skill). A component's tests
  cover its checklist item's test plan.
- Hot-path benchmarks call `b.ReportAllocs` and must report zero allocations per operation.

## Protocol models
- The goal is to know the code runs a protocol TLC checked; a new bug is a bonus, not the measure.
  [From spec to code](docs/design/protocol-models.md#protocol-models) is the workflow: model, build under the gate,
  check conformance, settle each discrepancy in the code or the spec, heavy runs at milestones.
- `models/` holds the TLA+ specs; a spec is right until shown wrong, and code follows it. A spec
  may be missing a detail: patching it keeps the protocol, and it passes its `ci` run before it
  merges. No item waits for a `deep` run.
- Before changing a protocol file, run `scripts/model-gate.sh for <file>` and read the rules it
  lists, rather than the whole spec.
- `scripts/lint.sh` runs the gate. A commit to a protocol file changes a spec under `models/` too, or
  says why not in a body line `Model: none, <reason>`: a new step, message or rule of a protocol
  needs the model; timers, buffers and accounting do not. "Not modelled" is no reason: say which promise the
  step keeps, to whom, and the Go test that breaks without it
  ([what a reason must say](docs/design/protocol-models.md#protocol-models)). A new protocol gets its model before its
  code, and the code's commits name that commit in their line. The gate reads commits already made,
  so run lint again after committing.
- A change that makes a fault or a protocol path cost more fails `scripts/fault-cost.sh` or
  `scripts/pathcost.sh --check`: fix it, or raise the baseline in the same commit, with a `Trade-off:`
  body line naming the row ([the rule](docs/design/automation.md#when-to-fix-and-when-to-warn)).
- No output from `for` does not mean no rule applies: many rules have no plant yet.
- A new `neg-*.cfg` gets a row in `scripts/model-rules.tsv`, naming its Go plant and test, or the
  unticked checklist item that owes them.

## Gate
- A commit that fixes a bug says `Fixes #N` and, in a line of its own, `Introduced-by: <commit>`, the one that brought the bug to
  main, when a run of the failing test or the history shows it; leave the line out rather than guess. `scripts/dev/flow.py`
  counts from it how often a landed change causes a bug, and how long until it is found.
- A change reaches main only through `scripts/land.sh <name>` after pushing it as `gate/<name>`
  (`git push origin HEAD:gate/<name>`): it lands only when the `gate` workflow and every workflow whose
  paths the change touches (`posix`, `maelstrom`, `getting-started`) passed on that exact commit, and no run there failed.
  The gate fails fast, in two stages: stage 2 starts only when all of stage 1 passed, and `scripts/gate-stages-test.sh`, run by lint, proves the two
  together are the whole plan.
  A commit of tidy files alone (pages of text: `scripts/tidy.sh`) needs no gate: `scripts/land.sh --tidy <branch>` lands it once
  `scripts/lint.sh --full` passed on it. A gated change lands rebased over such commits after the same lint, its patches unchanged or already whole on main; else it is refused.
  After a red gate, a fix that changes `_test.go` files alone keeps the gate jobs, pregate checks and random-round seeds those files cannot reach
  (`scripts/gate-keep.sh`, [the rule](docs/design/automation.md#after-a-fix-of-test-files-alone)); not lint, nor `posix`, `maelstrom` and `getting-started`,
  and any other changed file, testdata too, takes the full gate.
  `scripts/gate-branch.sh` is the offline fallback when GitHub Actions is unavailable.
- What GitHub Actions runs, we run: a workflow holds its trigger, runner, permissions, tool setup, caches and artifacts, and each
  step calls one script of `scripts/` that runs the same on any machine, whose size is an environment variable (lint checks it).
- A job on a self-hosted runner runs only on `push`, `schedule` or `workflow_dispatch`, never on
  `pull_request`: its `runs-on` or `if:` says so.
- Runners: GitHub hosted (40 jobs across the account), `rs-mac` (two Linux arm64 runners in the Mac's
  Lima VM `rs-ci`, started on demand by `scripts/dev/rs-ci.sh`, which books it in the Mac's ledger), and `sys2` and
  `sys2-gate` (the OVH SYS-2 box). Every self-hosted runner is
  Linux. The gate's plan places each model job
  where it finishes first, cached passes skipped; test, seeds and conform run on hosted. `try` and
  `models` are dispatched from main with the commit to check out (`sha`), so a workflow change reaches
  every branch once it lands. `sweep` (hosted, half-hourly, yields to gates) and the fleet on idle machines widen
  the seed sweep; `models` runs every deep configuration and the sims nightly, `conform` the
  conformance check on `sys2`.
- Order of claim on runners: gates, then suites started by hand (at most 15 jobs), then an agent's runs, then sweep, soak and fleet.
- Agents' runs go through the tools in `scripts/dev/` (its README is the map): `pregate.sh` once before
  review, `round.sh` once before the gate of a Go change (every seeded test it reaches over random seeds, which
  the gate does not run; `lane.py` asks for its record), `boxrun.sh` for a package, seed or ci TLC run (placed on a
  machine with room by that machine's cpu/memory ledger, else on hosted within 30 s), `tryrun.sh` for
  wide seed runs on hosted, `deeprun.sh` for a deep configuration, `ci-supply.py` for runner supply,
  demand and the run queue. On the Mac itself, `~/.claude/bin/res` books cpu and memory.
- Model budgets: a `ci` or negative configuration passes within 600 s on an M4 Pro and gets 2,000 s
  on a GitHub runner; a `deep` one 8,100 s and 19,800 s. Past `deep`'s budget a configuration is
  `heavy`, run on the M4 Pro at milestones and never in CI.

## Comments
- Default to no comments. Write code whose names and structure make intent clear.
- Only comment a constraint the code cannot express: a workaround for an external bug,
  a non-obvious invariant, a reason something that looks wrong is intentional.
- Never comment what the next line does, never leave "changed X to Y" or "added for task Z"
  notes. That history goes in the commit message.
- Exported identifiers get a one-line doc comment that starts with their name; nothing more.
- When editing existing code, don't add comments to lines you didn't need to change.

## Documents
- `docs/design/` is the design, including every decision and why it was made, one topic per file
  and its README the map; `docs/checklist/` the reviewable pieces of phases 1 to 7, one file per
  phase or part of one, each open item with its test plan by
  test name, a finished one cut to one line by the commit that ticks it; `docs/glossary.md` explains the
  terms they use; `docs/operator/`, the operator's guide, is what the site publishes, with the blog
  and the glossary. One source: operator pages say how and what to expect, design pages why (linked,
  never copied). The `design-doc` skill says which change goes where.
- No tracked file passes 60 KiB of Markdown or 1,000 lines of Go, tests included
  (`scripts/sizes.sh`, run by lint); `third_party/`, `spikes/`, `studies/` and generated Go are
  exempt. Split a topic that outgrows its file into files of their own, and list them in the
  index. Files over the limit when the rule came in are on its allowlist, which only shrinks.
- Docs say what the spec and code can't: decisions and why, with the alternatives rejected;
  contracts in plain words; a map into specs and packages; operating facts (budgets, how to run,
  open questions, tech debt). They don't restate spec actions or code steps, or trace-mapping
  rules (those live in `tools/tracedata` and `tools/votersdata`, with a rule's reason beside it).
- Code and docs are fact-dense: they state what is true now, arranged so a reader learns it in
  one pass, never by replaying the file from its start. The reasoning behind a change, per-test
  evidence, state counts, timings and discrepancy tables go in its commit message. A reversed
  decision is rewritten as the new decision; never append "changed X" or "update:" blocks.
- When a doc needs updating, rewrite the section, or the whole doc, rather than patch or append.
  Before adding content, look for it elsewhere in the doc and related docs, and merge.
- A record worth keeping on purpose gets a file of its own, saying what it measures, what it
  doesn't, and the commit and date of each entry: `docs/benchmarks/` holds benchmark results
  kept to compare later changes against.

## Spikes and studies
- `spikes/` holds throwaway experiments that answered one design question each, and `studies/`
  findings about other projects. Both are kept as records: their code is not part of the module,
  is not linted, and may need the commit it was written against to build. The `spike` skill
  says how to run a new one.

## Tech debt
- `docs/tech-debts.md` lists every workaround, version pin and pre-release dependency,
  each with why it exists and what must be true to remove it.
- When you add one, add its entry in the same change. When you touch code or a dependency
  an entry covers, check whether its exit condition is met.
- When an entry is resolved, remove the workaround and delete the entry. Don't mark it
  done or move it to a "resolved" list; git history keeps that.
