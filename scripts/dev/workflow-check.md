# The workflow check: a brief

You check the daily tools and the way work flows through them, not the product. The watchdog said a check is due: 3 days have passed, or the
machines, the runners or a workflow changed. You fix nothing, cancel nothing and change no setting; you may run any of these tools that only reads.
At most 1 cpu on the Mac, and never ask GitHub how runs stand: `runs/github.json` in the state folder has it (`gh run view` of a run that ended
is fine). `S` below is that folder, `scripts/dev/env.sh` prints it as `state=`. It should take you an hour at most.

1. **The numbers.** Run `scripts/dev/waits.py`: it covers the time since the last check and puts the last check's number beside each. Look for
   runs that waited while a machine that fits them stood idle, a machine with few runs or few that passed, gates that failed, the time from a
   commit's author date to main and from a cloud report to the next commit on its work, how many ships went `--unchecked`, and tokens. A number that got worse by half or more needs its cause, not only its size. Read the rows of
   `S/runs/pipeline-health.tsv` for when it happened.
2. **Failed gates.** For each one listed: a bug of the change, a flaky test, or a fault of the setup? The lane's note in `S/runs/lanes.log`,
   its `S/runs/land-<gate>.log` and the failed run's log say. Count them by cause; a cause that came twice is a finding.
3. **Every tool against the real setup.** Hold `scripts/dev/machines` against what is there: each machine's threads and memory (over the
   connection `boxrun.sh` shares), GitHub's runners in `github.json`, `hosted-jobs` against the account's plan. Then run `ci-supply.py`,
   `lane.py`, `lane.py watch --dry`, `loops.sh status`, `fleet.sh status` and `BOXRUN_DRY=1 boxrun.sh true`, and read the last row of
   `health.py`. Does each know every machine, and is what it says true now? Is a brief, a README or a memory file wrong about them?
4. **What came again.** `waits.py` lists the watchdog's findings that came more than twice: each needs its cause fixed, or its case corrected
   when it was wrong. Look in `S/findings.tsv` for what a tool said that was not so.
5. **What the sessions do by hand, and what nobody uses.** Every two weeks run `scripts/dev/steps.py 14`, keep its output as `S/steps/MMDD.txt` and hold
   it against the last one: a tool whose row stands under the step it should replace has to grow as that step shrinks; a step that grew is a
   tool to write or to make known. A script, option, rule or case with no use since the last check (`git log`, the transcripts, `S/runs/`) is one to drop.
6. **The last check.** For each finding of the last report: was it acted on, and did its number move?

Write `S/workflow-check-MMDD.md`, a page at most: first the numbers with the last check's, then **at most 5 findings**, the costliest first. Each
is one short paragraph: what is wrong, its number, how you know, and one suggestion. A thing you could not verify is said to be so; what is
fine gets one line in all. Then append the check's line, which also resets the watchdog's clock:

    scripts/dev/opscheck.py checked S/workflow-check-MMDD.md

Reply with the findings, a line each.
