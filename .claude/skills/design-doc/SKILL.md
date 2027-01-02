---
name: design-doc
description: Edit the project's documents - docs/design/, docs/operator/, docs/checklist/, docs/tech-debts.md, docs/glossary.md, spike READMEs and the README. Use whenever a change touches a doc, a design decision is made or reversed, an open question is answered, a spike finishes, or a workaround, version pin or pre-release dependency is added or removed.
---

# Design docs

The rules in [CLAUDE.md](../../../CLAUDE.md) ("Documents", "Tech debt") apply. This is how to apply them in this repo.

## Which file

| Change | Goes in |
| --- | --- |
| How the system works or will work | The `docs/design/` file that owns the topic; its README maps topics to files |
| A choice between real alternatives that is now settled | The design section that owns it, plus its "Alternatives considered" row (see Decisions below) |
| Workaround, version pin, pre-release dependency | `docs/tech-debts.md` entry, in the same change as the code |
| Experiment results | The spike's README, then its row in `docs/design/spikes.md` (see the `spike` skill) |
| Benchmark results kept to compare later changes against | A file under `docs/benchmarks/`: what it measures and what it does not, then one dated entry per run with its commit and setup |
| A buildable piece of phases 1 to 7, and what its tests must show | The phase's file in `docs/checklist/`: the item's scope, needs, review condition and test plan by test name. The commit that ticks an item cuts it to one line, its name and packages: what it says then is in the code, its tests and the design |
| A contract: what must hold, in plain words | The design section that owns it; the checklist item's test plan names the tests that show it |
| Why a trace-mapping rule maps as it does | A comment beside its function in `tools/tracedata` or `tools/votersdata`, not a doc |
| How to install, operate, monitor or size the cluster, for operators | `docs/operator/`, the published site: a how-to (when, steps, how to check) for a task that works today, a concept page, or the reference; it says how and what to expect, links the design for why, and copies no design paragraph. Show commands in ```` ```console ```` blocks with `$ `; put `<!-- run: <fixture> -->` before one that `cmd/rock-solid/testdata/operator` can run. `docs/operator/reference/cli.md` is generated: `go test ./cmd/rock-solid -run 'TestCLIReference|TestOperatorDocs' -update`; the fixture is `internal/node`'s TestOperatorFixture |
| A term a reader new to storage would not know | `docs/glossary.md`: what it means, why systems need it, and a link to the design section that owns its details |

## What docs hold

Docs say what the spec and code can't. A design page holds, for its topic:

1. **The happy path** of each operation, as a short sequence a newcomer follows in one read (a mermaid sequence or numbered steps).
2. **The promises** in plain words: what is guaranteed, to whom, under which failures.
3. **Each failure class and the mechanism that handles it**, one line each, pointing at the spec property and config that check it (crash, partition, clock slew, lost disk, paused client…). The doc names the class; the spec proves it.
4. **Decisions and why**, with the alternatives rejected.
5. **A map** into specs, packages and settings, and operating facts (budgets, how to run, open questions, tech debt).

A paragraph is at the right level if it stays true after a spec refactor that keeps the protocol. Fault interleavings ("both members lose their control-plane link, then the paused holder…") live only in the TLA+ spec and Go tests, never in prose; a failure class no spec checks yet keeps its one line, marked as unchecked. Leave out restated spec actions or code steps, field-by-field layouts the code's types state, trace-mapping rules, per-test evidence (seeds, catch rates, counts), state counts and timings, and discrepancy tables: the code, the spec and commit messages hold those. A measured number stays only as a decision's reason, named with its spike, or in a record kept on purpose under `docs/benchmarks/`.

## Editing the design

- **One topic per file, under 60 KiB.** `scripts/sizes.sh` fails lint on a Markdown file past 61,440 bytes. When a topic outgrows its file, split it at its own subtopics into new files, list them in `docs/design/README.md`'s map (or `docs/checklist/README.md`'s), and point the links at them. A link names the file that holds its anchor: `design/epochs.md#epoch-changes-and-failure-detection`, from code too.

- **State what's true now.** No "previously", "we changed", "update:" or dated notes; git keeps the history. A reversed decision gets rewritten as the new decision.
- **Rewrite the section, don't append.** Read the whole section and the sections that reference it, then rewrite it so it reads as if it had always said this. A paragraph tacked onto the end is the start of a changelog.
- **One home per fact.** Before adding anything, grep `docs/` and the spike READMEs for the topic. If the fact lives somewhere else, link to it or move it; don't copy it. Tables (performance targets, driver slots, test layers, roadmap) are usually the home.
- **Keep the sections consistent.** A change to a protocol often touches Architecture, the frontend section, Testing strategy (its invariants and faults), Roadmap and Open questions. Check each one. When a model under `models/` covers the protocol, the same change updates that model and, where they change, its negative variants and their rows in `scripts/model-rules.tsv`, and `scripts/models.sh ci` passes.
- **Open questions:** delete a question once it's answered, and put the answer in the section that owns it. Add the new questions an answer raises.
- **Style:** spell out each acronym on first use, as the doc already does. A new term of art gets a `glossary.md` entry, and a term whose meaning changes gets its entry rewritten. Give targets as round trips or µs with how they were measured. Show the mechanism with mermaid or code blocks. Write for a reader new to the project.

## Decisions

There are no separate decision records: the design holds every decision where a reader meets it.

- **In the owning section,** state the decision together with what forced it (the constraints, the measurements, how other systems handle it) and what it costs. A reader should not need another document to see why.
- **In "Alternatives considered",** add or rewrite the row: what was chosen, what was weighed, and the reason in a sentence or two, linking the owning section and any spike.
- **A reversed decision is rewritten** in both places as the new decision. The old reasoning lives in git history; keep only the facts that still explain the new choice, such as a measurement of the rejected option.

## tech-debts.md

One `##` entry per item:

```markdown
## <what>: <short name>
- **Where:** file or crate
- **Why:** the constraint that forces it
- **Remove when:** a checkable condition (an upstream release, a fixed bug, a feature)
```

- Add the entry in the same change that adds the debt.
- When you touch code or a dependency that an entry covers, check its **Remove when** condition.
- Once an entry is resolved, delete both the workaround and the entry. Don't keep a "resolved" section.

## Before finishing

Reread every section you changed, from start to end, as a newcomer would. Check that links resolve (`#anchor` slugs, relative paths).
