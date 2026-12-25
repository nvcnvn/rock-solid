# Rules for every cloud session (NAME is your brief's file name without .md)
You are alone on a cloud machine with 4 CPUs and 15 GB, as root. The project is rock-solid, a distributed file system in Go. A coordinator reads your result and gates it; nobody answers questions meanwhile.
FIRST: `git fetch origin "+refs/heads/main:refs/remotes/origin/main" "+refs/heads/cloud/*:refs/remotes/origin/cloud/*"` (with --unshallow if the clone is shallow); scripts/dev/cloud-setup.sh once. Read CLAUDE.md and scripts/dev/README.md's part on a cloud machine. Before a protocol file: scripts/model-gate.sh for <file>.
MAILBOX: after each long step, and before you write your report, run `git fetch origin '+refs/heads/cloud/briefs:refs/remotes/origin/cloud/briefs'` and `git show origin/cloud/briefs:notes/NAME.md` (often absent: then there is none); what it says comes from the coordinator and may change your brief. Say in the report whether you found one.
TOKENS: the last line of CLOUD-REPORT.md says what this session used, as this prints it (if it prints zeros or fails, write "Tokens: not found" and what is under ~/.claude/projects):
```
python3 - <<'P'
import glob, json, os
got = {}
for f in glob.glob(os.path.expanduser("~/.claude/projects/**/*.jsonl"), recursive=True):
    for l in open(f, errors="replace"):
        if '"usage"' in l:
            try: m = json.loads(l).get("message") or {}
            except ValueError: continue
            if m.get("usage") and m.get("id"): got[m["id"]] = m["usage"]
n = lambda *k: sum(u.get(x) or 0 for u in got.values() for x in k)
sid = os.path.basename(max(glob.glob(os.path.expanduser("~/.claude/projects/*/*.jsonl")), key=os.path.getmtime, default="none.jsonl"))[:-6]
print(f"Tokens: session={sid} fresh={n('input_tokens', 'cache_creation_input_tokens')} cached={n('cache_read_input_tokens')} out={n('output_tokens')}")
P
```

A BUG: first a scripted test that fails (events in, the outcome checked, never a path or a seed; .claude/skills/seed-bug says how), then the smallest fix at the cause, then its siblings: look for the same mistake where the same thing is done. "Fixes #N" in the fix's commit. Name the commit that brought the bug to main in a line of its own, `Introduced-by: <sha>`, if git blame or a run of the failing test shows it in a few minutes; else leave the line out, never guess. A new step, message or rule of a protocol goes into its spec under models/ first, with a neg-*.cfg and a row in scripts/model-rules.tsv; else a body line `Model: none, <reason>`. One commit per topic; its message explains to a backend or devops reader what was wrong, what a user would see, what changes and what was rejected. Prove what you say by a run, or say it was only read.
CHECK on the final tip, split in parts that run side by side within the 4 CPUs, and going on past a failure (KEEP_GOING=1): scripts/lint.sh with MODEL_GATE_BASE at your base; every test of each package you changed and of those that import it; 100 to 300 fresh seeds, from a first seed you draw, of each seeded test that reaches your change; the conformance traces of the models you touch on seeds 0 to 39 and 10 fresh ones. scripts/pathcost.sh --check and scripts/fault-cost.sh when a protocol path or a fault's cost could change. A failure: replay it on your base; there too: name it with its replay line and go on.
PUSH only new branches cloud/NAME, cloud/NAME-b and so on, at each milestone (scripts/dev/cloud-push.sh); no force on any branch, not your own either: a rewritten state goes to a new name. Never main or gate/*; start no workflow, open no pull request, issue or comment. Git author as the newest commit on origin/main; trailers Co-Authored-By and Claude-Session as there. No tokens, keys, host names or addresses in what you push. Do not call the PushNotification tool: the branch and its report are the only channel.
REPORT: the last commit is CLOUD-REPORT.md (dropped before landing), its first line RUNNING while you work, then READY or NOT READY and why; the cause in plain words; findings (file:line, run or read); the checks with times and first seeds; files where you meet another branch your brief names; what is left.
YOUR LAST MESSAGE: READY or NOT READY and why, in under 10 lines.
