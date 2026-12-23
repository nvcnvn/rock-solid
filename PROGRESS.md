# Progress of the checks of cloud/base-tests9 (tip b93ecb518, base 7d0285cb1)
Interim; CLOUD-REPORT.md in the last commit is the result.

## 1. Lint: passed
`MODEL_GATE_BASE=7d0285cb1 scripts/lint.sh`, 119 s. govulncheck skipped: the machine's network refuses its host.

## The look at the traced index version (Mapped): interim
- A wrong listing of my own, a member that holds the kept version clean, is rejected at its peer line (TestConformScriptedPrimaryChange, line 18 of 39).
- With no Mapped record, or one equal to the logged version, the branch's own wrong listing (listImageHolder in TestConformScriptedGatedImage) passes: tracedata takes the newest logged version when the record is missing.
- With a wrong index (mapOnReplay, over a restart with a pending write) the record is right about the index and the wrong listing passes at that decision; the run ends unable to read an acknowledged write. The same at 7d0285cb1, so not new.
- tracedata takes the value of a disk's last answer of an interval, not of the reply the decision used.

## 2. Packages: so far all pass
internal/chunkstore 1,129 pass, 8 skip, 2,572 s; internal/raftshard, internal/trace, tools/tracedata, tools/votersdata and 20 packages that import one of them. Left: internal/fsclient, internal/node.

## 3. Conformance: every trace of 5 seeds and the scripted ones pass, 1,854 s
The plants run now.

## 4. Models: the six configurations with torn lists pass
neg-give-way-unclean and neg-revert-non-whole break what they expect. The other epoch configurations run now, the shortest first.
