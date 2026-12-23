# Progress of the checks of cloud/base-tests9 (tip b93ecb518, base 7d0285cb1)
Interim; CLOUD-REPORT.md in the last commit is the result.

## 1. Lint: passed
`MODEL_GATE_BASE=7d0285cb1 scripts/lint.sh`, 119 s. govulncheck skipped: the machine's network refuses its host.

## The look at the traced index version (Mapped): interim
- A wrong listing of my own, a member that holds the kept version clean, is rejected at its peer line (TestConformScriptedPrimaryChange, line 18 of 39).
- With no Mapped record, or one equal to the logged version, the branch's own wrong listing (listImageHolder in TestConformScriptedGatedImage) passes: tracedata takes the newest logged version when the record is missing.
- With a wrong index (mapOnReplay, over a restart with a pending write) the record is right about the index and the wrong listing passes at that decision; the run ends unable to read an acknowledged write. The same at 7d0285cb1, so not new.
- tracedata takes the value of a disk's last answer of an interval, not of the reply the decision used.

- Without the check's exemption for a replay-gated version, every unplanted trace tried passes: 27 scripted, the primary-change seeds 0 to 9 and the 3 fixed ones, resend seeds 0 to 2.

## 2. Packages: all pass
29 whole packages, internal/chunkstore 2,572 s, internal/fsclient 1,332 s, internal/node 463 s.

## 3. Conformance: every trace of 5 seeds and the scripted ones pass, 1,854 s
The plants pass: slow over 3 seeds, resend over 2. `plants rest` over 2 seeds failed on oldReport, which passes the check on seeds 0 and 1 at 7d0285cb1 too and is caught on 6 of the script's own 10 seeds at both: the window was too small. All three parts run again over 10 seeds.

## 4. Models: the six configurations with torn lists pass; the others run, the shortest first

## 5. Seeds: internal/raftshard passes; internal/chunkstore runs
