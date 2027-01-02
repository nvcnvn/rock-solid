---
name: design-doc
description: Edit the project's documents - docs/design/, docs/operator/, docs/checklist/, docs/tech-debts.md, docs/glossary.md, spike READMEs and the README. Use whenever a change touches a doc, a design decision is made or reversed, an open question is answered, a spike finishes, or a workaround, version pin or pre-release dependency is added or removed.
---

# Design docs

"Documents" in [CLAUDE.md](../../../CLAUDE.md) applies. Lint checks links, page indexes, file sizes and the lines of a tech debt.

## Which file

| Change | Goes in |
| --- | --- |
| How the system works; a contract, in plain words | The `docs/design/` page that owns the topic (its README is the map) |
| A settled choice | That page's section, and its row in "Alternatives considered" |
| Workaround, version pin, pre-release dependency | `docs/tech-debts.md`, in the code's change |
| Experiment results | The spike's README, then its row in `docs/design/spikes.md` |
| Benchmark results kept for comparison | `docs/benchmarks/`: what it measures and what not, one dated entry a run with commit and setup |
| A piece to build, and what its tests must show | Its `docs/checklist/` file: scope, needs, review condition, test plan by test name. The commit that ticks it cuts it to one line: its name and packages |
| Why a trace-mapping rule maps so | A comment in `tools/tracedata` or `tools/votersdata` |
| Installing, operating, sizing | `docs/operator/`: a how-to (when, steps, how to check) for what works today, a concept page, or the reference |
| A term new to a storage newcomer | `docs/glossary.md`: what it means, why systems need it, a link to its section |

Operator pages: commands in ```` ```console ```` blocks with `$ `, and `<!-- run: <fixture> -->` before one that `cmd/rock-solid/testdata/operator` can run (made by `internal/node`'s TestOperatorFixture).
`reference/cli.md` is generated: `go test ./cmd/rock-solid -run 'TestCLIReference|TestOperatorDocs' -update`.

## What docs hold

A design page holds: the happy path of each operation in one read; the promises, to whom, under which failures; each failure class in one line with the mechanism and the spec property and config that
check it, or "unchecked"; the decisions and why, with what was rejected; a map into specs, packages, settings and operating facts.

It stays true after a refactor of the spec that keeps the protocol. So leave out fault interleavings (spec and Go tests), restated spec or code steps, field layouts, trace-mapping rules,
per-test evidence, state counts, timings. A measured number stays only as a decision's reason, named with its spike, or in `docs/benchmarks/`.

## Editing

- Read the whole section and those that link to it, then rewrite it as if it had always said this. A reversed decision is rewritten too; of the old one keep only facts that explain the new.
- One home per fact: grep `docs/` and the spike READMEs first, then link or move, never copy.
- A protocol change often touches the architecture, frontend, testing, roadmap and open-question sections: check each. Its model, the negative variants and their rows in `scripts/model-rules.tsv` change with it.
- Delete an answered open question, put the answer in its section, add the questions it raises.
- A decision stands with what forced it and what it costs; a reader needs no other page to see why.
- Spell out an acronym on first use. Targets are round trips or µs, with how they were measured. Show a mechanism with mermaid or code.
- At the end, reread each changed section from its start as a newcomer.

A tech debt: `## <what>: <short name>`, then `- **Where:**` file, `- **Why:**` the constraint, `- **Remove when:**` a condition one can check.
