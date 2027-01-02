#!/usr/bin/env python3
"""testfail.py LOG...: what failed in a log of go test, seeds.sh or TLC, or the last lines of a job at GitHub that failed with none of them: each failed test with what it said (5 lines: the first message of each place in the code that
spoke, past 3 places the first and the last 2, as a t.Log in a loop may fill pages before the failure; then the last one's further lines), where its panic is in our code,
and the command that replays it. testsum.sh prints it under its counts, and mutants.py names a mutant's killers with it."""
import re, sys

MOST, LINES, WIDTH = 10, 5, 400  # failures printed of a log, lines of each, characters of a line
MODULE = re.compile(r"^github\.com/[^/\s]+/[^/\s]+/")
OWN = re.compile(r"^\t\S*?(?<!/src)/((?:internal|cmd|tools|third_party)/\S+\.go:\d+)")
RESULT = re.compile(r"\s*--- (FAIL|PASS|SKIP): (\S+)")


class Fail:
    """Fail is one failed test, or a build, a crash or a TLC error, which stand under the name they have."""

    def __init__(self, name, said=()):
        self.name, self.said, self.pkg, self.panic, self.frame, self.replay, self.started = name, [], "", "", "", "", False
        for line in said:
            self.hear(line)

    def hear(self, line):
        m = re.search(r"replay: (go test .*)", line)
        if m:
            self.replay = self.replay or m[1].strip()
        elif line.strip():
            self.said.append(line.strip()[:WIDTH])

    def message(self):
        blocks, block = {}, []
        for line in self.said:
            m = re.match(r"\S+\.go:\d+: ", line)
            if m or not blocks:
                block = []
                blocks.setdefault(m and m[0], block)  # what a place says again goes nowhere
            block.append(line)
        *heads, last = blocks.values() or [[]]
        heads = [b[0] for b in (heads if len(heads) < 3 else [heads[0], heads[-1]])]
        return [*heads, *last[:LINES - len(heads)]]

    def command(self):
        if self.replay or not self.name.startswith("Test") or not self.pkg:
            return self.replay
        return f"go test -count=1 -run '^{self.name.split('/')[0]}$' ./{self.pkg}"


def failures(lines):
    """failures is the Fails of a log's lines, in their order; a parent that said nothing stands for none once a subtest of it failed."""
    found, said, running, now, panicking, build, last, before_job = [], {}, None, None, None, None, [], 0
    told = 0  # the failures before this result line
    for line in lines:
        line = line.rstrip("\n")
        if line.startswith("== job "):
            before_job = len(found)
        elif line.startswith("##[error]Process completed") and len(found) == before_job:
            found.append(Fail("the command", last))
        last = [*last, line][-3:] if line.strip() else last
        if m := re.match(r"=== (?:RUN|CONT|NAME|PAUSE)\s+(\S+)", line):
            running, now, panicking = m[1], None, None
        elif m := RESULT.match(line):
            before = said.pop(m[2], ())
            now = panicking = None
            if m[1] == "FAIL":
                now = Fail(m[2], before)
                found.append(now)
        elif m := re.match(r"(?:panic|fatal error): (.*)", line):
            if panicking:
                continue
            panicking = now if now else Fail(running or "a crash", said.pop(running, ()))
            if not now:
                found.append(panicking)
            hung = []
            panicking.panic, panicking.started, now = line[:WIDTH], bool(now or running), None
        elif panicking and not line.startswith(("FAIL", "ok ")):
            if m := re.match(r"\t\t(Test\S+) \(", line):  # the tests a timeout found running
                hung = hung + [m[1]]
                panicking.name, panicking.started = ", ".join(hung), True
            elif (m := re.search(r"\.(Test\w+)\(", line)) and not panicking.started:
                panicking.name, panicking.started = m[1], True
            elif (m := OWN.match(line)) and not panicking.frame:
                panicking.frame = m[1]
        elif m := re.match(r"(?:FAIL|ok)\s+([\w./-]+)(.*)", line):
            # Killed, or ended by itself, a package names no test; a model configuration or a trace check has none.
            if line.startswith("FAIL") and len(found) == told and not any(f.name in m[2] for f in found if f.name.startswith("Test")):
                name = MODULE.sub("", m[1])
                found.append(Fail(name, [m[2].lstrip(": ")] if line.startswith("FAIL ") else [*last[:-1], "no test of it is named: killed, or it ended by itself"]))
            for f in found:
                f.pkg = f.pkg or (MODULE.sub("", m[1]) if line.startswith("FAIL") else "")
            said, running, now, panicking, build, told = {}, None, None, None, None, len(found)
        elif re.match(r"# \S+", line):
            build = Fail(f"build of {MODULE.sub('', line[2:]).split()[0]}")
        elif build and re.match(r"\S*\.go:\d+:\d+: |vet: ", line):
            if all(f.name != build.name for f in found):
                found.append(build)
            build.hear(line)
        elif re.match(r"Error: ", line):
            if not (found and found[-1].name == "TLC"):
                found.append(Fail("TLC"))
            found[-1].hear(line)
        elif now and line[:1].isspace():
            now.hear(line)
        elif now and line.strip():
            now = None
        elif running and not now and line[:1].isspace():
            said.setdefault(running, []).append(line)
    return [f for f in found if f.said or f.panic or not any(g.name.startswith(f.name + "/") for g in found)]


def show(fails):
    for f in fails[:MOST]:
        print(f"failed: {f.name}" + (f" ({f.pkg})" if f.pkg and f.pkg not in f.name else ""))
        for line in f.message():
            print(f"    {line}")
        if f.panic:
            print(f"    {f.panic}" + (f", at {f.frame}" if f.frame else ""))
        if f.command():
            print(f"    replay: {f.command()}")
    if len(fails) > MOST:
        print(f"failed: {len(fails) - MOST} more")


if __name__ == "__main__":
    for path in sys.argv[1:]:
        with open(path, errors="replace") as log:
            show(failures(log))
