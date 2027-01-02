## Before every commit, and before review
- `scripts/lint.sh` before every commit, and again after it: its model gate reads commits already made. It runs every check that needs no machine time, and each
  refusal says what to do. Fix the code rather than suppress a finding; a `//lint:ignore` that is right gives its reason.
- Build commands with `scripts/build.sh`, which writes to the ignored `bin/`; lint refuses a committed binary.
- Before review: `scripts/dev/pregate.sh` once. Before the gate of a Go change: `scripts/dev/round.sh` once. [scripts/dev/README.md](scripts/dev/README.md) says which tool to take for what.

## Go
- Everything but `cmd/` and `tools/` lives under `internal/`. Packages there are sans-IO, except `loop`, `driver/…`, `frontend/…`, `csi` and the test-only `testenv`
  (`docs/design/modularity.md`). Protocol logic goes in a sans-IO package, never in a frontend.
- In a sans-IO package, as lint checks: no goroutine, channel, `select`, `sync`, clock, `os`, `net`, `syscall`, `unsafe` or `range` over a map. Time comes from `ctx.Now`
  (`CLOCK_BOOTTIME`) and `ctx.Raw` (`CLOCK_MONOTONIC_RAW`), randomness from a seeded `math/rand/v2` source the machine owns.
- A time daemon can slew `ctx.Now` by up to 22.6%, so what must hold across nodes, such as a lease, is counted on both clocks: a holder stops on whichever runs
  faster, a grantor waits for the slower ("Lease time" in `docs/design/epochs.md`).
- A corrupt message or failed disk is an event to handle; panic only on a broken invariant of the machine's own state.
- On the data path ("Runtime in Go" in `docs/design/modularity.md`): one epoll loop per core on raw descriptors, never a goroutine per connection, `net.Conn`, channel, `select`
  or `time.Timer`; no allocation per operation; bulk data pointer-free and off the Go heap; I/O buffers as pool handles; hand-written encodings. Elsewhere, write ordinary Go.
- Tests feed events and assert on actions, with no mocks. Fuzz every decoder. Hot-path benchmarks call `b.ReportAllocs` and report zero. Register a new invariant with the
  simulator in the same change. A component's tests cover its checklist item's test plan.
- A seed that finds a bug becomes a scripted test before the fix: valid state and events in, the invariant checked on the state out, never a path or a seed (the `seed-bug` skill).

## Protocol models
- The goal is to know the code runs a protocol TLC checked ([from spec to code](docs/design/protocol-models.md#protocol-models)). A spec in `models/` is right until shown
  wrong, and code follows it; a patch of a missing detail keeps the protocol and passes its `ci` run before it merges. No item waits for a `deep` run.
- Before changing a protocol file, run `scripts/model-gate.sh for <file>` and read the rules it lists, not the whole spec. No output does not mean no rule applies.
- A commit to a protocol file changes a spec too, or has a body line `Model: none, <reason>`. A new step, message or rule of a protocol needs the model; timers, buffers and accounting do
  not. "Not modelled" is no reason: say which promise the step keeps, to whom, and the Go test that breaks without it. A new protocol gets its model before its code, whose commits
  name that commit in the line.
- A change that makes a fault or a path cost more fails lint: fix it, or raise the baseline in the same commit with a `Trade-off:` body line naming the row
  ([the rule](docs/design/automation.md#when-to-fix-and-when-to-warn)).
- A new `neg-*.cfg` gets a row in `scripts/model-rules.tsv`: its Go plant and test, or the unticked checklist item that owes them.
- Budgets of a configuration on an M4 Pro: `ci` and negative 600 s (2,000 s on a GitHub runner), `deep` 8,100 s (19,800 s). Past that it is `heavy`, run on the M4 Pro at milestones, never in CI.

## The gate
- A change reaches main only by `scripts/land.sh <name>`, after `git push origin HEAD:gate/<name>` and a pass of the `gate` workflow and of each workflow whose paths it touches
  (`posix`, `maelstrom`, `getting-started`) on that exact commit. Never push main by hand. Pages of text alone: `scripts/land.sh --tidy <branch>`, no gate.
  `scripts/gate-branch.sh` is the fallback when GitHub Actions is unavailable.
- A commit that fixes a bug says `Fixes #N` and, in a line of its own, `Introduced-by: <commit>`, when a run of the failing test or the history shows it; leave the line out rather than guess.
- After a red gate, a fix of `_test.go` files alone keeps the results those files cannot reach ([the rule](docs/design/automation.md#after-a-fix-of-test-files-alone)); any other file takes the full gate.
- What GitHub Actions runs, we run: each step of a workflow calls one script of `scripts/` that runs the same on any machine, its size an environment variable.
- A job on a self-hosted runner runs only on `push`, `schedule` or `workflow_dispatch`, never on `pull_request`, and its `runs-on` or `if:` says so: the repository is public, and a stranger's
  pull request would run on our machines.
- Runners go to gates first, then suites started by hand (at most 15 jobs), agents' runs, then sweep, soak and fleet. Heavy runs go through `scripts/dev/`, and on the Mac itself through `~/.claude/bin/res`.

## Comments
- Default to none: names and structure say what the code does. Comment only a constraint the code cannot express: a workaround for an external bug, a non-obvious invariant, a reason
  something that looks wrong is intentional.
- Never what the next line does, and never "changed X to Y" or "added for task Z": that goes in the commit message.
- Exported identifiers get a one-line doc comment that starts with their name; nothing more. Editing code, add no comment to lines you didn't need to change.

## Documents
- `docs/design/` is the design with every decision and its why, `docs/checklist/` the pieces to build, each open item with its test plan by test name, a finished one cut to one line by the
  commit that ticks it, `docs/operator/` the published guide: how and what to expect, linking the design for why, never copying it. The `design-doc` skill says which change goes where; use it for any page.
- Pages say what the spec and code can't, state what is true now, and are rewritten, not appended to: no "changed X", no "update:". Evidence, counts and timings of a change go in its commit message.
- No tracked file passes 60 KiB of Markdown or 1,000 lines of Go, tests included (lint): split it by topic. The allowlist of old ones only shrinks.
- `docs/tech-debts.md` lists every workaround, version pin and pre-release dependency. Add the entry in the change that adds the debt; when you touch what an entry covers, check its exit
  condition; when it is met, delete the workaround and the entry.
- `spikes/` (throwaway experiments, the `spike` skill) and `studies/` (findings about other projects) are records: not part of the module, not linted.
