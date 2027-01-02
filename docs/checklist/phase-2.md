# Phase 2: protocol models

- [x] **TLA+ and TLC** (lib, `models`)
- [x] **Epoch change model** (test, `models`)
- [x] **Sessions and fencing model** (test, `models`)
- [x] **Cache-mode recall model** (test, `models`)
- [x] **Purge model** (test, `models`)
- [x] **Model-to-simulator map** (test)
- [x] **Model gate** (test, `scripts/model-gate.sh`, `scripts/model-rules.tsv`)
- [ ] **Models in CI** (test, `.github/workflows/models.yml`, `scripts/models.sh`). The `gate` workflow runs a job per `ci` and negative configuration with no pass cached under the hash of its spec, configuration and TLC version, and the nightly `models` workflow a job per model of `scripts/models.sh sim` and per `deep` configuration with no cached pass, failing past 5.5 hours; a `heavy` configuration runs on the M4 Pro at milestones, never in CI ([Testing strategy](../design/testing.md#testing-strategy)). Left: every `deep` configuration passing on the runner. `epoch/deep-image-restart.cfg` and `voters/deep-restart.cfg` reach the time limit on a slow runner: each passes within it, or moves to `heavy` with its reason in `scripts/model-times.tsv`. Tests: a nightly `models` run with every `deep` job passing or skipped on a cached pass, recorded in its summary.
- [x] **Keep rule's clean source in the epoch model** (test, `models`, `internal/chunkstore`)
- [x] **The voters model's rounds ask in its liveness checks** (test, `models`)
- [x] **The fence checked with the leave taken** (test, `models`)
- [x] **Spec mutation** (test, `tools/specmut`, `scripts/specmut.sh`)
  - [ ] Every model's mutants run and each survivor classified in [the cost record](../benchmarks/protocol-cost.md), as compare's are: recall, purge, voldel and sessions on their full `ci` sets, voters and the epoch model on the sets the record names. Tests: none by name; the record's tables.
  - [ ] Mutants of what a spec's sets, state definitions and properties say, which today's do not reach: every conjunct of a set's filter, in actions too, of a definition below action level and of an invariant or property. A probe comes first: one run of each configuration evaluates every such filter and property with each conjunct taken out beside the whole, and only a conjunct whose removal changed a value somewhere gets a mutant; one that never did is redundant, out of the configurations' reach, or part of a rule that checks nothing, and is listed. A mutant then runs the negative configurations as well as the `ci` ones, and is caught when a negative no longer breaks the property it names. Tests: `TestMutantsReachSetFiltersAndProperties`, `TestAProbeMarksOnlyAConjunctThatDecides` (a filter whose list is one column out of line has none that does), `TestANegativeThatPassesCatchesItsMutant`.
  - [x] Mutants as a fleet chunk kind
- [x] **Happy-path cost** (test, `scripts/pathcost.sh`, `models/*/pathcost-*.cfg`)
