#!/usr/bin/env python3
"""steps.py [DAYS]: what the agents' sessions of the last DAYS (default 8) spent their calls on, from Claude Code's transcripts of this repository's worktrees.
Three tables: each kind of call with its number, its share of the cost (the characters it brought in, times the replies that read them again) and how many
sessions made it; the steps a tool of ours could take over, beside the uses of the tools that do; the repository's files that shells read most.
It prints counts, kinds and names of tracked files only, nothing of what a transcript says. workflow-check.md has it run every two weeks."""
import collections, glob, json, os, re, subprocess, sys, time

# The first pattern a command matches is its kind.
KINDS = [(n, re.compile(p, re.S)) for n, p in (
    ("gh run view, log", r"gh run view|gh api .*actions"), ("gh run list", r"gh run list"), ("gh issue", r"gh issue"),
    ("after.sh", r"after\.sh"), ("a wait loop (until, sleep)", r"\buntil |\bwhile .*sleep|^sleep "), ("mutants.py", r"mutants\.py"),
    ("boxrun, tryrun, rs-test", r"boxrun|tryrun|rs-test\.sh"), ("round, pregate, lint", r"round\.sh|pregate|lint\.sh"),
    ("model-gate, models.sh, TLC", r"model-gate|models\.sh|deeprun|tlc"), ("go test", r"go test"), ("go build, vet, fmt", r"go (build|vet)|gofmt"),
    ("an edit by python", r"python3 - <<|python3 -c"), ("git commit, rebase, add", r"git (commit|rebase|add|cherry|apply|checkout|worktree)"),
    ("git show, log, diff, status", r"git (-C \S+ )?(show|log|diff|status|blame|grep)"), ("fn.sh", r"fn\.sh"),
    ("reads a log", r"(tail|cat|grep|head|sed|less).*(runs/|\.log|\.output)"), ("reads a handoff or brief", r"(cat|sed|head|tail|cut).*handoff/"),
    ("sed -n of a source", r"sed -n"), ("grep", r"\bgrep|\brg\b"), ("cat, head, ls, find", r"\b(cat|head|ls|find|wc)\b"))]
STEPS = [(n, re.compile(p)) for n, p in (
    ("plants mutants by a script of its own", r"(?<!scripts/dev/)\bmut(ant|s|f|l)?\w*\.(sh|py)|MUTANT"), ("  uses mutants.py", r"dev/mutants\.py"),
    ("sleeps, then looks", r"(^|[;\n&] *)sleep \d\d+"), ("loops until a log says something", r"until .*grep.*(log|out|txt)"),
    ("asks how a run stands", r"gh run view[^;\n]*--json"), ("  uses after.sh", r"dev/after\.sh"),
    ("greps a test log for what failed", r"grep[^|;\n]*(--- FAIL|\^FAIL|\^ok|FAIL\\\||FAIL\|)"), ("reads a run's log at GitHub", r"gh run view[^;\n]*--log"),
    ("  uses testsum.sh", r"testsum\.sh"), ("prints lines of a Go file by number", r"sed -n [^;|\n]*\d+,\d+p[^;|\n]*\.go"), ("  uses fn.sh", r"dev/fn\.sh"),
    ("reads the source of boxrun, tryrun, round, pregate", r"(sed|head|cat|grep)[^;\n]*(boxrun|tryrun|round|pregate)\.sh"),
    ("replays a seed", r"seeds\.first|SEEDS_RANGE"), ("looks for the commit that did it", r"git (log|show)[^;\n]*(-S|-L|-G)|git blame"),
    ("runs an older commit in a worktree", r"worktree add"), ("prints from code for a look", r"(println|Printf|fmt\.Print|t\.Logf)"),
    ("writes a handoff or lessons", r"(handoff|lessons)/[\w-]*\.md"), ("ssh or limactl by hand", r"limactl|ssh "), ("res ls", r"res ls"))]
FILE = re.compile(r"(?:docs|scripts|models|internal|cmd|tools)/[\w./-]+\.\w+|CLAUDE\.md")


def kind(command):
    command = re.sub(r"^\s*(cd \S+\s*(&&|;)\s*)+", "", command)
    return next((n for n, p in KINDS if p.search(command)), "other commands")


class Row:
    """Row is what one kind of call came to."""

    def __init__(self):
        self.calls = self.chars = self.cost = 0
        self.sessions = set()

    def add(self, session, chars, cost=0):
        self.calls, self.chars, self.cost = self.calls + 1, self.chars + chars, self.cost + cost
        self.sessions.add(session)


def session(path):
    """session yields a transcript's calls: the tool, its command or file, the characters it gave, and the replies after it."""
    calls, chars, replies = [], {}, set()
    with open(path, errors="replace") as lines:
        for line in lines:
            try:
                m = json.loads(line).get("message") or {}
            except (ValueError, AttributeError):
                continue
            if m.get("role") == "assistant":
                replies.add(m.get("id"))  # a reply of several parts has a line of each
            for b in m.get("content") if isinstance(m.get("content"), list) else ():
                if b.get("type") == "tool_use":
                    calls.append((b["id"], b["name"], str(b["input"].get("command") or b["input"].get("file_path") or ""), len(replies)))
                elif b.get("type") == "tool_result":
                    c = b.get("content") or ""
                    chars[b.get("tool_use_id")] = len(c) if isinstance(c, str) else sum(len(x.get("text", "")) for x in c if isinstance(x, dict))
    for i, name, text, at in calls:
        yield name, text, chars.get(i, 0), len(replies) - at


def main():
    if {"-h", "--help"} & set(sys.argv):
        return print(__doc__)
    days = float(sys.argv[1]) if len(sys.argv) > 1 else 8
    here = os.path.dirname(os.path.realpath(__file__))
    main_ = os.path.dirname(subprocess.run(["git", "-C", here, "rev-parse", "--path-format=absolute", "--git-common-dir"], capture_output=True, text=True, check=True).stdout.strip())
    tracked = set(subprocess.run(["git", "-C", here, "ls-files", "--full-name", ":/"], capture_output=True, text=True, check=True).stdout.split("\n"))
    folders = os.path.expanduser("~/.claude/projects/") + re.sub(r"[/.]", "-", main_)
    found = [f for f in glob.glob(glob.escape(folders) + "-*/*.jsonl") if os.path.getmtime(f) > time.time() - days * 86400]
    kinds, steps, files = (collections.defaultdict(Row) for _ in range(3))
    for path in found:
        for name, text, chars, after in session(path):
            kinds[kind(text) if name == "Bash" else name].add(path, chars, chars * after)
            if name not in ("Bash", "Read"):
                continue
            for step, p in STEPS:
                if p.search(text):
                    steps[step].add(path, chars)
            for f in set(FILE.findall(text)) & tracked:
                files[f].add(path, chars)
    cost = sum(r.cost for r in kinds.values()) or 1
    print(f"{len(found)} sessions in {days:g} days, {sum(r.calls for r in kinds.values())} calls, {sum(r.chars for r in kinds.values()) // 1000} k characters\n")
    line = "{:52} {:>8} {:>6} {:>9} {:>7} {:>9}".format
    print(line("kind of call", "sessions", "calls", "k chars", "a call", "cost"))
    for n, r in sorted(kinds.items(), key=lambda x: -x[1].cost)[:24]:
        print(line(n, len(r.sessions), r.calls, r.chars // 1000, r.chars // r.calls, f"{100 * r.cost / cost:.1f} %"))
    print("\n" + line("step", "sessions", "calls", "k chars", "a call", ""))
    for n, _ in STEPS:
        r = steps[n]
        print(line(n, len(r.sessions), r.calls, r.chars // 1000, r.chars // max(r.calls, 1), "").rstrip())
    print("\n" + line("file", "sessions", "calls", "k chars", "a call", ""))
    for n, r in sorted(files.items(), key=lambda x: -len(x[1].sessions))[:20]:
        print(line(n, len(r.sessions), r.calls, r.chars // 1000, r.chars // r.calls, "").rstrip())


if __name__ == "__main__":
    main()
