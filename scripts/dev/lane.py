#!/usr/bin/env python3
"""lane.py: the table of the work under way, a line a lane (a branch and who works on it).
  lane.py [--all]               the table, the paths two lanes both touch, and what waits for someone; --all: lanes ended over a day ago and every
                                such path too
  lane.py set LANE KEY=VALUE... changes a line, or adds it: stage (building review fixing gate landed stopped), next, note, gate (the
                                name after gate/ of the branch that carries it), branch (default: LANE); an empty value clears one.
                                stage=landed only when origin/main holds the branch or its gate; --by-hand says it landed in another
                                form, and the table shows that somebody said so
  lane.py free                  open checklist items, and which of them name a path a lane works on
  lane.py ship LANE --reviewed COMMIT [--on main|GATE]
                                sends a reviewed branch to the gate: a clean tree, rebased if need be onto the gate in flight (or onto GATE, or
                                main), no private value, lint, pushed as gate/<lane>, its lander started. It stops at the first that fails; run again
                                after it was cut short, it finishes. COMMIT is a commit's id, of 7 digits or more. Refused unless the tip is COMMIT
                                or differs from it by a rebase alone (an empty range-diff), or when it holds commits of a lane that has not shipped
  lane.py batch NAME LANE:COMMIT... [--force] [--dry] [--on main|GATE]
                                one gate for several reviewed lanes: each lane's own commits, cherry-picked onto the base ship would pick, on a
                                branch and worktree NAME, shipped as ship does; the lanes turn gate (and landed) with it. Refused: a lane not at
                                its reviewed COMMIT, a protocol lane (models/ or the model gate's files), two lanes that touch one package unless
                                --force. --dry: the checks and the commits, and nothing made; --on as ship's
  lane.py batch-drop NAME LANE [--force]
                                after NAME's gate failed: which lanes touch the packages that failed; LANE goes back to fixing and NAME-2, the
                                batch without it and the lanes stacked on it, ships. Refused when no lane touches them, or LANE does not,
                                unless --force. After a rebuild that stopped, run it again
  lane.py lander LANE           starts the lander of the lane's gate again, after one that died
  lane.py watch [--dry]         looks for what is stuck, every 10 minutes from night-dispatch.sh; it stops and restarts nothing. Each new finding is
                                a line of findings.tsv in the state folder (time, case, lane or program, what to look at), again after a day,
                                and once more when it clears; the open ones are in the table. --dry: says what it finds, and writes nothing
Typed: the stage, the next step, the note. Read: the worktree, the tip and the last sign of life (git, wt-guard's claims, the owning
agents' transcripts, a process that runs in the worktree), the gate's state (the file of runs ghrun.sh's waiters share) and whether it
landed (origin/main as last fetched). The paths a lane plans to touch are lanes/<branch>.txt in the state folder, one a line, with `note: <other
branch> <path> ...` for an overlap that was looked at. The table is lanes.json there, its log runs/lanes.log."""
import contextlib, fcntl, glob, json, os, re, shlex, subprocess, sys, time

DEV = os.path.dirname(os.path.abspath(__file__))
ENV = dict(l.split("=", 1) for l in subprocess.run([f"{DEV}/env.sh"], capture_output=True, text=True, check=True).stdout.splitlines())
MAIN, STATE, REPO = ENV["main"], ENV["state"], ENV["repo"]
HOME = os.path.expanduser("~")
TABLE, LOG, RUNS, FINDINGS = f"{STATE}/lanes.json", f"{STATE}/runs/lanes.log", f"{STATE}/runs/gh-runs.json", f"{STATE}/findings.tsv"
STAGES = ("building", "review", "fixing", "gate", "landed", "stopped")
WORKED, ENDED = STAGES[:3], STAGES[4:]
os.environ["PATH"] += ":/usr/sbin:/sbin"  # launchd's jobs lack them: lsof, sysctl
SSH = ["ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=10"] + (["-i", ENV["key"], "-o", "IdentitiesOnly=yes"] if ENV["key"] else [])
os.environ["GIT_SSH_COMMAND"] = shlex.join(SSH)


def run(*a, cwd=MAIN, timeout=60):
    """run returns the command's exit code and its output; 124 when it took too long."""
    try:
        p = subprocess.run(a, capture_output=True, text=True, errors="replace", cwd=cwd, timeout=timeout, stdin=subprocess.DEVNULL)
        return p.returncode, p.stdout.strip() if p.returncode == 0 else (p.stdout + p.stderr).strip()
    except subprocess.TimeoutExpired:
        return 124, f"{a[0]} gave no answer in {timeout} s"


def git(*a, **k):
    rc, out = run("git", *a, **k)
    return out if rc == 0 else ""


@contextlib.contextmanager
def table():
    """table yields the state, {"lanes": {name: line}, ...}, alone with it, and writes it back."""
    with open(TABLE + ".lock", "a") as l:
        fcntl.flock(l, fcntl.LOCK_EX)
        t = read()
        yield t
        with open(TABLE + ".new", "w") as f:
            json.dump(t, f, indent=1)
        os.replace(TABLE + ".new", TABLE)


def read():
    try:
        with open(TABLE) as f:
            return json.load(f)
    except FileNotFoundError:
        return {"lanes": {}}


def log(text):
    with open(LOG, "a") as f:
        f.write(f"{time.strftime('%Y-%m-%dT%H:%M:%S%z')} {text}\n")


def ago(t):
    m = int(time.time() - t) // 60
    return f"{m}m" if m < 120 else f"{m // 60}h" if m < 2880 else f"{m // 1440}d"


# ---------------------------------------------------------------- what is read

def worktrees():
    """worktrees returns the path each branch is checked out at."""
    out, path = {}, ""
    for l in git("worktree", "list", "--porcelain").splitlines():
        if l.startswith("worktree "):
            path = l[9:]
        elif l.startswith("branch refs/heads/"):
            out[l[18:]] = path
    return out


def processes():
    """processes returns {pid: (parent, seconds since it started, command)}."""
    out = {}
    for l in run("ps", "-axo", "pid=,ppid=,etime=,command=")[1].splitlines():
        m = re.match(r"\s*(\d+)\s+(\d+)\s+(?:(\d+)-)?(?:(\d+):)?(\d+):(\d+)\s+(.*)", l)
        if m:
            days, hours, mins, secs = (int(x or 0) for x in m.groups()[2:6])
            out[int(m[1])] = (int(m[2]), ((days * 24 + hours) * 60 + mins) * 60 + secs, m[7])
    return out


def life(lane, path, procs, others):
    """life returns when the lane last showed a sign of life, in its worktree or one named after it (<worktree>-review), unless that one is
    another lane's: others are the worktrees of them all."""
    def under(p, top):
        return p == top or p.startswith(top + "-")

    def ours(p):
        return under(p, path) and not any(under(p, o) for o in others if o != path and under(o, path))
    seen = [int(git("log", "-1", "--format=%ct", lane["branch"], "--") or 0)]
    if not path:
        return seen[0]
    with contextlib.suppress(OSError, ValueError):
        with open(f"{HOME}/.cache/wt-guard/claims.json") as f:
            for wt, c in json.load(f).items():
                if ours(wt):
                    seen += [c["at"]] + [os.path.getmtime(t) for t in glob.glob(f"{os.path.dirname(STATE)}/*/subagents/agent-{c['owner']}.jsonl")]
    if time.time() - max(seen) > 3600:
        # An agent that waits for a run writes nothing. A run over 3 hours old is no sign: it may hang.
        pid = 0
        for l in run("lsof", "-a", "-d", "cwd", "-u", str(os.getuid()), "-Fpn")[1].splitlines():
            if l[:1] == "p":
                pid = int(l[1:])
            elif l[:1] == "n" and ours(re.match(re.escape(os.path.dirname(path)) + "/[^/]*|", l[1:])[0]) and procs.get(pid, (0, 1e9))[1] < 3 * 3600:
                return time.time()
    return max(seen)


def lane_trees(lanes, trees):
    """lane_trees returns the worktrees of the lanes not ended, trees being what worktrees returns."""
    return [trees[l["branch"]] for l in lanes.values() if l["stage"] not in ENDED and l["branch"] in trees]


def on_main(sha):
    """on_main says whether main holds the commit, or each of its commits rebased, as land.sh lands a gate over blog commits. One that was
    reverted later still counts."""
    if run("git", "merge-base", "--is-ancestor", sha, "origin/main")[0] == 0:
        return True
    left = git("cherry", "origin/main", sha)
    return bool(left) and "+" not in {l[0] for l in left.splitlines()}


def runs_file():
    """runs_file returns GitHub's newest 100 runs from the file ghrun.sh's waiters share, refreshed if a minute old, or None without a
    recent one."""
    run("bash", "-c", '. "$1"; ghrun_refresh', "lane", f"{DEV}/ghrun.sh", timeout=90)
    try:
        with open(RUNS) as f:
            r = json.load(f)
        return r["runs"] if time.time() - r["at"] < 600 else None
    except (OSError, ValueError):
        return None


def gate(name, runs):
    """gate returns the commit of gate/<name> and its state: landed, FAILED <workflows>, running, passed or unknown."""
    sha = git("rev-parse", "-q", "--verify", f"refs/remotes/origin/gate/{name}")
    if not sha:
        return "", "not pushed"
    if on_main(sha):
        return sha, "landed"
    last = gate_runs(name, sha, runs)
    if "gate" not in last:
        return sha, "unknown"
    bad = [w for w, r in last.items() if r["status"] == "completed" and r["conclusion"] not in ("success", "skipped")]
    if bad:
        return sha, "FAILED " + " ".join(sorted(bad))
    left = [w for w, r in last.items() if r["status"] != "completed"]
    return sha, "running " + " ".join(sorted(left)) if left else "passed"


def gate_runs(name, sha, runs):
    """gate_runs returns the newest run of each workflow on gate/<name> at sha, {workflow: run}."""
    # One commit may have two gates, a second try's beside the first's: the runs are the branch's, as land.sh reads them.
    def ours(r):
        return r["head_sha"] == sha and r.get("head_branch") == f"gate/{name}"
    mine = [r for r in runs or [] if ours(r)]
    if runs is not None and not any(r["path"].endswith("/gate.yml") for r in mine):
        with contextlib.suppress(ValueError):
            mine = [r for r in json.loads(run("gh", "api", f"repos/{REPO}/actions/runs?head_sha={sha}&per_page=100")[1])["workflow_runs"] if ours(r)]
    return {os.path.basename(r["path"])[:-4]: r for r in sorted(mine, key=lambda r: r["id"])}


# ---------------------------------------------------------------- the paths lanes touch

INDEX = ("scripts/seeds.sh", "scripts/sizes.sh", "scripts/model-rules.tsv", "docs/checklist/", "docs/glossary.md")


def package(path):
    """package returns what a changed path counts as: its folder, or itself for a doc or a script; none for an index file, which all touch."""
    if path.startswith(INDEX):
        return None
    return path if path.startswith(("docs/", "scripts/", ".github/")) else os.path.dirname(path) or path


def touched(branch, others=()):
    """touched returns the paths a lane plans to touch or has changed, and its notes. A commit of another branch, which it is stacked on or that
    is stacked on it, is not its change: it counts for the branch under it."""
    paths, notes = set(), []
    with contextlib.suppress(OSError):
        with open(f"{STATE}/lanes/{branch}.txt") as f:
            for l in (l.strip() for l in f):
                if l.startswith("note:"):
                    notes.append(l[5:])
                elif l and l[0] != "#":
                    paths.add(l.rstrip("/"))
    under = [f"^{o}" for o in others if o != branch and run("git", "merge-base", "--is-ancestor", o, branch)[0] == 0]
    changed = git("log", "--format=", "--name-only", branch, "^origin/main", *under, "--").splitlines()
    return paths | {p for p in map(package, changed) if p}, notes


def both(a, b):
    """both returns what two sets of paths share: a path in both, or the one inside a folder the other has."""
    return {max(x, y, key=len) for x in a for y in b if x == y or x.startswith(y + "/") or y.startswith(x + "/")}


def overlaps(lanes, everything):
    """overlaps returns a line for each two lanes that touch one path neither has a note about."""
    branches = [l["branch"] for l in lanes.values()]
    t = {n: touched(l["branch"], branches) for n, l in lanes.items()}
    out, names = [], list(t)
    for i, a in enumerate(names):
        for b in names[i + 1:]:
            if a in lanes[b].get("members", {}) or b in lanes[a].get("members", {}):
                continue  # a batch holds its members' changes, cherry-picked
            shared = both(t[a][0], t[b][0])
            noted = {p for p in shared for x, y in ((a, b), (b, a)) for n in t[x][1] if n.split()[:1] == [lanes[y]["branch"]] and p in n}
            new = sorted(shared - noted)
            if new:
                few = len(new) if everything else 4
                out.append(f"{a} and {b} both touch {' '.join(new[:few])}" + (f" and {len(new) - few} more (--all)" if new[few:] else ""))
    return out


def free():
    busy = set().union(*(touched(l["branch"])[0] for l in read()["lanes"].values() if l["stage"] not in ENDED))
    for f in sorted(glob.glob(f"{MAIN}/docs/checklist/*.md")):
        with open(f) as lines:
            for m in (re.match(r"- \[ \] \*\*(.+?)\*\* \(([^)]*)\)", l) for l in lines):
                if m:
                    named = set(re.findall(r"`((?:internal|cmd|tools|models|scripts)/[^`]*)`", m[2]))
                    hit = both(named, busy)
                    print(f"{'BUSY ' + ','.join(sorted(hit)) if hit else 'free':40.40} {os.path.basename(f)[:-3]:26.26} {m[1][:60]:60} {' '.join(sorted(named))}")


# ---------------------------------------------------------------- ship

def stop(text):
    sys.exit(f"lane: stopped: {text}")


def must(*a, **k):
    """must returns git's output, and stops when git fails."""
    rc, out = run("git", *a, **k)
    return stop(f"git {a[0]} failed: {out}") if rc else out


def same(reviewed, tip, onto):
    """same returns nothing when tip is reviewed or a rebase of it that changed no commit, else how the two differ. onto is what tip goes
    on; a reviewed commit that onto holds already, as it landed meanwhile, may be gone."""
    if reviewed == tip:
        return ""
    merges = must("rev-list", "--merges", tip, reviewed, f"^{onto}")
    if merges:
        return f"a merge, which a range-diff leaves out: {merges[:9]}"
    diff = must("range-diff", "--no-color", "--abbrev=40", f"{onto}..{reviewed}", f"{onto}..{tip}", timeout=300)
    held = {l[2:] for l in must("cherry", onto, reviewed).splitlines() if l[0] == "-"}
    odd = []
    for l in diff.splitlines():
        m = re.match(r" *(?:\d+|-): +(\S+) ([=!<>]) ", l)
        if m and not (m[2] == "=" or m[2] == "<" and m[1] in held):
            odd.append(re.sub(r"\b([0-9a-f]{9})[0-9a-f]{31}\b", r"\1", l))

    def files(rev):
        return {f: kind for kind, _, f in (e.partition("\t") for e in must("ls-tree", "-rz", rev).split("\0"))}
    # A range-diff says only that a binary file differs, not how, and of a new file it shows the text, not that it became a link or a program.
    stat = [l.strip("\n").split("\t", 2) for l in must("log", "--format=", "--numstat", "--no-renames", "-z", f"{onto}..{tip}").split("\0")]
    new = must("diff", "--name-only", "--no-renames", "--diff-filter=A", "-z", f"{onto}...{tip}").split("\0")
    was, now = files(reviewed), files(tip)
    odd += [f"file {f}" for f in sorted({l[2] for l in stat if l[:2] == ["-", "-"]} | set(new)) if was.get(f) != now.get(f)]
    return "\n".join(odd)


def ancestor(a, b):
    return run("git", "merge-base", "--is-ancestor", a, b)[0] == 0


def in_flight(lanes, runs):
    """in_flight returns the gates that may still land, {name: commit}: the table's, and any gate/ branch with a gate run under way, less
    those on a gate that failed."""
    last = {r["head_branch"][5:]: r for r in sorted(runs, key=lambda r: r["id"])
            if r["path"].endswith("/gate.yml") and (r.get("head_branch") or "").startswith("gate/")}
    names = {l["gate"] for l in lanes.values() if l["stage"] == "gate" and l.get("gate")}
    states = {n: gate(n, runs) for n in names | {n for n, r in last.items() if r["status"] != "completed"}}
    good = {n: sha for n, (sha, state) in states.items() if sha and state != "landed" and not state.startswith("FAILED")}
    failed = {sha for sha, state in states.values() if state.startswith("FAILED")} | \
             {r["head_sha"] for r in last.values() if r["status"] == "completed" and r["conclusion"] != "success"}
    failed = [f for f in failed - set(good.values()) if not on_main(f)]
    return {n: sha for n, sha in good.items() if not any(ancestor(f, sha) for f in failed)}


def made_on(branch, sha):
    """made_on says whether a commit, rather than a checkout or a reset, put the branch at sha."""
    return any(re.match(rf"{sha} (commit|cherry-pick|am|revert|rebase)\b", l)
               for l in git("reflog", "show", "--format=%H %gs", f"refs/heads/{branch}", "--").splitlines())


def beneath(lanes, name, tip, base):
    """beneath returns the lanes not ended whose commits the tip holds and base does not: their review is not this lane's. Where two branches
    part, the commits below are the one's that made the last of them, so a lane stacked on this one is not beneath it."""
    mine = lanes[name]["branch"]
    for n, l in lanes.items():
        part = git("merge-base", tip, f"refs/heads/{l['branch']}") if l["stage"] not in ENDED and l["branch"] != mine else ""
        if part and "+" in {c[0] for c in must("cherry", base, part).splitlines()} and (made_on(l["branch"], part) or not made_on(mine, part)):
            yield n


def base_of(name, l, on):
    """base_of returns the name and commit of what the lane goes on: what --on names, else the newest gate in flight, else main."""
    if on == "main":
        return "main", must("rev-parse", "origin/main")
    if on:
        on = on.removeprefix("gate/")
        return f"gate/{on}", git("rev-parse", "-q", "--verify", f"refs/remotes/origin/gate/{on}") or stop(f"origin has no gate/{on}")
    runs = runs_file()
    if runs is None:
        stop("GitHub does not say which gates are in flight: try again later, or name one with --on GATE or --on main")
    gates = in_flight(read()["lanes"], runs)
    if l.get("gate") in gates:
        stop(f"gate/{l['gate']} of this lane may still land: wait for it, or cancel its run (scripts/dev/cancel.sh), then: lane.py set {name} gate=")
    top = {sha: n for n, sha in gates.items()
           if not any(sha != o and ancestor(sha, o) for o in gates.values())}
    if len(top) > 1:
        stop(f"{' and '.join('gate/' + n for n in sorted(top.values()))} are in flight, neither on the other: name the one to go on with --on")
    return next(((f"gate/{n}", sha) for sha, n in top.items()), ("main", must("rev-parse", "origin/main")))


def landers(name, procs):
    """landers returns the processes that wait to land gate/<name>: land-after.sh, by its older name too, or land.sh by hand (its --check lands nothing)."""
    return [p for p, (_, _, cmd) in procs.items()
            if re.search(rf"(?:land-after|coord-landafter3|land)\.sh (?:gate/)?{re.escape(name)}(?: |$)", cmd)]


def lander(name):
    """lander runs land-after.sh for the lane's gate in a session of its own, so it outlives the caller's."""
    l = read()["lanes"].get(name, {})
    if not l.get("gate") or not l.get("base"):
        stop(f"{name} has no gate that ship pushed")
    if landers(l["gate"], processes()):
        stop(f"gate/{l['gate']} has a lander already")
    path = f"{STATE}/runs/land-{l['gate']}.log"
    with open(path, "a") as f:
        p = subprocess.Popen([f"{DEV}/land-after.sh", l["gate"], "x", l["base"]], cwd=MAIN, stdin=subprocess.DEVNULL, stdout=f, stderr=f,
                             start_new_session=True)
    time.sleep(1)
    if p.poll():
        stop(f"the lander of gate/{l['gate']} ended at once, see {path}; then: lane.py lander {name}")
    log(f"{name}: lander of gate/{l['gate']} started")
    print(f"lane: the lander runs; its log is {path}")


def commit_id(reviewed):
    """commit_id returns the full id of a reviewed commit named by its id."""
    full = git("rev-parse", "-q", "--verify", f"{reviewed}^{{commit}}")
    # A name is whatever it points at now, the tip most of all.
    if not re.fullmatch("[0-9a-f]{7,40}", reviewed) or full and not full.startswith(reviewed):
        stop(f"--reviewed takes the id of the commit that was reviewed, 7 digits or more, not the name {reviewed}")
    return full or stop(f"there is no commit {reviewed}")


def fetch():
    must("fetch", "-q", "origin", "+refs/heads/main:refs/remotes/origin/main", "+refs/heads/gate/*:refs/remotes/origin/gate/*", timeout=180)


def ship(name, reviewed, on):
    l = read()["lanes"].get(name) or stop(f"no lane {name}: lane.py set {name} stage=review")
    members = l.get("members", {})
    if not os.access(ENV["hosts"], os.R_OK):
        stop(f"no private file {ENV['hosts']}, without which the private check looks for keys and tokens alone: scripts/dev/README.md has its format")
    path = worktrees().get(l["branch"]) or stop(f"branch {l['branch']} is not checked out in any worktree")
    lock = open(f"{STATE}/runs/ship.lock", "a")
    try:
        fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
    except BlockingIOError:
        stop("another ship is under way, and neither would see the other's gate")

    def clean():
        if out := must("status", "--porcelain", cwd=path):
            stop(f"{path} has uncommitted or untracked files: commit or remove them\n{out}")
        if git("symbolic-ref", "-q", "--short", "HEAD", cwd=path) != l["branch"]:
            stop(f"{path} is no longer on {l['branch']}")
        return must("rev-parse", "HEAD", cwd=path)
    tip = clean()
    full = commit_id(reviewed)
    fetch()

    def check(tip, base, before=None):
        odd = same(full, tip, base)
        if odd:
            if before:
                must("reset", "-q", "--hard", before, cwd=path)
            stop(f"{l['branch']} at {tip[:9]} is not what was reviewed at {full[:9]}:\n{odd}\n" +
                 (f"That is what the rebase onto {base[:9]} made of it, and the branch is back where it was: rebase it by hand, and have it reviewed"
                  if before else f"Have the difference reviewed, then ship it --reviewed {tip[:9]}"))
    # The table's line comes before the push, so a ship that was cut short has left its gate there.
    sha, state = gate(l["gate"], runs_file()) if l.get("gate") and l.get("base") else ("", "")
    if sha == tip and state != "landed" and not state.startswith("FAILED"):
        if landers(l["gate"], processes()):
            stop(f"gate/{l['gate']} of this lane may still land, and has its lander")
        check(tip, l["base"])
        print(f"lane: gate/{l['gate']} holds {tip[:9]} already, and nothing waits to land it")
        change(name, {"stage": "gate", "next": "lands by itself"})
        return lander(name)
    under, base = base_of(name, l, on)
    check(tip, base)
    below = [n for n in beneath(read()["lanes"], name, tip, base) if n not in members]
    if below:
        stop(f"{l['branch']} holds commits of {' and '.join(below)}, not shipped yet, which its review did not read: ship that first, or rebase without them")
    if not ancestor(base, tip):
        print(f"lane: rebasing {l['branch']} onto {under} ({base[:9]})", flush=True)
        rc, out = run("git", "rebase", "-q", base, cwd=path, timeout=600)
        if rc:
            run("git", "rebase", "--abort", cwd=path)
            stop(f"{l['branch']} does not rebase onto {under} ({base[:9]}): rebase it by hand, have what changed reviewed, and ship that\n{out}")
        before, tip = tip, clean()
        check(tip, base, before)
    if ancestor(tip, base):
        stop(f"{under} holds all of {l['branch']} already")
    res = [f"{HOME}/.claude/bin/res", "run", "--cpu", "2", "--mem", "4", "--minutes", "5", "--name", f"rock-solid {name}: lint", "--"]
    for what, cmd in ("the private check", [f"{DEV}/../private-check.sh"]), ("lint", res + ["scripts/lint.sh"]):
        print(f"lane: {what}", flush=True)
        if subprocess.run(cmd, cwd=path, stdin=subprocess.DEVNULL).returncode:
            stop(f"{what} failed, see above: fix it, have the fix reviewed, and ship the new tip")
    if clean() != tip:
        stop(f"{l['branch']} moved meanwhile: ship again")
    taken = {r.split("refs/heads/gate/")[1] for r in must("ls-remote", "origin", "refs/heads/gate/*").splitlines()}
    to = next(n for n in [name] + [f"{name}-{i}" for i in range(2, 1000)] if n not in taken)
    was = {n: read()["lanes"].get(n) for n in members}
    change(name, {"stage": "gate", "gate": to, "base": base, "next": "lands by itself"})
    for m in members:
        change(m, {"stage": "gate", "gate": to, "next": f"lands with {name}", "note": f"in batch {name}"})
    rc, out = run("git", "push", "-q", "origin", f"{tip}:refs/heads/gate/{to}", timeout=300)
    if rc:  # the server may have taken it all the same
        asked, there = run("git", "ls-remote", "origin", f"refs/heads/gate/{to}")
        if asked:
            stop(f"the push of gate/{to} failed, and origin does not say whether it has it: run the same again\n{out}")
        if not there.startswith(tip):
            with table() as t:
                t["lanes"] |= {name: l} | was
            stop(f"the push of gate/{to} failed: {out}")
    must("update-ref", f"refs/remotes/origin/gate/{to}", tip)
    log(f"{name}: shipped {tip[:9]} as gate/{to} on {under} {base[:9]}, reviewed at {full[:9]}")
    print(f"lane: pushed gate/{to} at {tip[:9]} on {under}:\n{git('log', '--format=%h %s', f'{base}..{tip}')}", flush=True)
    lander(name)


# ---------------------------------------------------------------- batches

def gated_alone(files):
    """gated_alone returns the files that make a change a protocol lane's: models/, or what the model gate calls a protocol file."""
    with open(f"{DEV}/../model-gate.sh") as f:
        text = f.read()
    protocol, exclude = (re.search(rf"^{k}='(.*)'$", text, re.M)[1] for k in ("protocol", "exclude"))
    return sorted(f for f in files if f.startswith("models/") or re.search(protocol, f) and not re.search(exclude, f))


def picks(tips, base):
    """picks returns each lane's own commits to cherry-pick onto base, oldest first, {lane: commits}, a lane stacked on another after it:
    those tip holds and base does not, by their patch, less those of the lanes before it."""
    order = sorted(tips, key=lambda n: sum(ancestor(o, tips[n]) for o in tips.values() if o != tips[n]))
    out = {}
    for n in order:
        mine = set(must("rev-list", tips[n], f"^{base}", *(f"^{tips[o]}" for o in out)).split())
        out[n] = [l.split()[1] for l in must("cherry", base, tips[n]).splitlines() if l[0] == "+" and l.split()[1] in mine]
    return out


def files_of(commits):
    return {f for c in commits for f in must("diff-tree", "--no-commit-id", "--name-only", "-r", c).splitlines()}


def plan(name, reviewed, force, on, old_gate=None):
    """plan checks the lanes of a batch, {lane: reviewed commit}, and returns its base's name and commit and each lane's commits to pick;
    old_gate is the failed gate of the batch it rebuilds, whose lanes may be at the gate."""
    lanes = read()["lanes"]
    if name in lanes or git("rev-parse", "-q", "--verify", f"refs/heads/{name}"):
        stop(f"{name} is taken: name the batch anew, or, if it stopped after its cherry-picks, lane.py ship {name} --reviewed <its tip>")
    for n in reviewed:
        l = lanes.get(n) or stop(f"no lane {n}")
        if l["stage"] in ENDED or l["stage"] == "gate" and not (old_gate and l.get("gate") == old_gate):
            stop(f"{n} is {l['stage']}" + (f" on gate/{l['gate']}" if l.get("gate") else "") + ": a batch takes lanes not yet at the gate")
    fetch()
    under, base = base_of(name, {}, on)
    tips = {}
    for n, full in reviewed.items():
        tips[n] = git("rev-parse", "-q", "--verify", f"refs/heads/{lanes[n]['branch']}") or stop(f"no branch {lanes[n]['branch']} of {n}")
        if odd := same(full, tips[n], base):
            stop(f"{n} at {tips[n][:9]} is not what was reviewed at {full[:9]}:\n{odd}")
        if merges := must("rev-list", "--merges", tips[n], f"^{base}"):
            stop(f"{n} holds a merge, which a cherry-pick does not take: {merges[:9]}")
        if below := [b for b in beneath(lanes, n, tips[n], base) if b not in reviewed]:
            stop(f"{n} holds commits of {' and '.join(below)}, not shipped yet, which its review did not read: batch them too, or rebase without them")
    commits = picks(tips, base)
    pkgs = {}
    for n, cs in commits.items():
        if not cs:
            stop(f"{under} holds all of {n} already")
        files = files_of(cs)
        if alone := gated_alone(files):
            stop(f"{n} changes {' '.join(alone[:4])}: a protocol lane gates alone, lane.py ship {n}")
        pkgs[n] = {p for p in map(package, files) if p}
    names = list(commits)
    shared = [(a, b, both(pkgs[a], pkgs[b])) for i, a in enumerate(names) for b in names[i + 1:] if both(pkgs[a], pkgs[b])]
    for a, b, paths in shared:
        print(f"lane: OVERLAP: {a} and {b} both touch {' '.join(sorted(paths))}")
    if shared and not force:
        stop("a failure in a package two lanes touch names neither: batch them apart, or add --force")
    print(f"lane: batch {name} on {under} ({base[:9]}):")
    for n, cs in commits.items():
        print(f"  {n}: " + git("log", "--no-walk=unsorted", "--format=%h %s", *cs).replace("\n", "\n    "), flush=True)
    return under, base, commits


def build(name, reviewed, under, base, commits, on):
    """build cherry-picks the planned commits onto base, on a branch and worktree name, records the batch, and ships it. ship picks the
    base again under its lock and rebases onto a gate pushed meanwhile."""
    path = f"{MAIN}/.claude/worktrees/{name}"
    must("worktree", "add", "-q", "-b", name, path, base)
    for n, cs in commits.items():
        rc, out = run("git", "cherry-pick", "--empty=drop", *cs, cwd=path, timeout=600)
        if rc:
            run("git", "cherry-pick", "--abort", cwd=path)
            run("git", "worktree", "remove", "--force", path)
            run("git", "branch", "-D", name)
            stop(f"{n} does not cherry-pick onto the lanes before it on {under}; the batch is gone: batch {n} apart, or rebase it\n{out}")
    change(name, {"stage": "review", "note": "lanes: " + " ".join(commits), "members": {n: reviewed[n] for n in commits}})
    ship(name, must("rev-parse", "HEAD", cwd=path), on)


def batch(name, specs, force, dry, on):
    reviewed = {}
    for s in specs:
        n, _, c = s.partition(":")
        reviewed[n] = commit_id(c)
    under, base, commits = plan(name, reviewed, force, on)
    if not dry:
        build(name, reviewed, under, base, commits, on)


FAILED_PACKAGE = re.compile(r"\bFAIL\s+(?:github\.com/[^/\s]+/[^/\s]+/)?((?:internal|cmd|tools)/[\w./-]*\w)")


def failed_packages(run_id):
    """failed_packages returns the packages a run's FAIL lines name, but for a seed that fails at main's tip too. gate.yml's fail-fast
    cancels the job that failed, so a job with a failed step is what failed, and its whole log is read."""
    rc, out = run("gh", "api", f"repos/{REPO}/actions/runs/{run_id}/jobs?per_page=100", timeout=120)
    if rc:
        stop(f"GitHub does not give run {run_id}'s jobs: {out[:200]}")
    pkgs = set()
    for j in json.loads(out)["jobs"]:
        if any(s.get("conclusion") == "failure" for s in j.get("steps") or []):
            rc, text = run("gh", "run", "view", "--job", str(j["id"]), "--log", timeout=300)
            if rc:
                stop(f"GitHub does not give job {j['id']}'s log: {text[:200]}")
            pkgs |= {m[1] for line in text.splitlines() if "fails at main's tip too" not in line for m in [FAILED_PACKAGE.search(line)] if m}
    return pkgs


def batch_drop(name, drop, force):
    """batch_drop sends the lane, and the lanes stacked on it, back to their authors after their batch failed, and ships the batch again
    without them. It changes nothing before the new batch's checks pass, so after one that stopped it runs again."""
    lanes = read()["lanes"]
    l = lanes.get(name) or stop(f"no lane {name}")
    members = l.get("members") or stop(f"{name} is not a batch")
    if drop not in members:
        stop(f"{drop} is not in {name}: {' '.join(members)}")
    if not l.get("gate") or not l.get("base"):
        stop(f"{name} has no gate that ship pushed")
    runs = runs_file()
    sha, state = gate(l["gate"], runs)
    if not state.startswith("FAILED"):
        stop(f"gate/{l['gate']} is {state}, not failed")
    failed = [r for r in gate_runs(l["gate"], sha, runs).values() if r["status"] == "completed" and r["conclusion"] not in ("success", "skipped")]
    pkgs = sorted(set().union(*(failed_packages(r["id"]) for r in failed)))
    dirs = {n: {os.path.dirname(f) for f in files_of(cs)} for n, cs in picks(members, l["base"]).items()}
    by = {p: [n for n in members if p in dirs[n]] for p in pkgs}
    ids = " ".join(str(r["id"]) for r in failed)
    for p in pkgs:
        print(f"lane: {p} failed, which {' and '.join(by[p]) or 'no lane of the batch'} touches")
    if not any(by.values()) and not force:
        stop(f"no lane of {name} touches what failed in run {ids}: replay it on main; failing there too, or a runner's fault, is no lane's: "
             f"gh run rerun --failed. --force drops {drop} all the same")
    if not any(drop in v for v in by.values()) and not force:
        stop(f"{drop} touches none of what failed: --force drops it all the same")
    tips = {n: git("rev-parse", "-q", "--verify", f"refs/heads/{lanes[n]['branch']}") for n in members}
    above = [n for n in members if n != drop and tips[n] and drop in beneath(lanes, n, tips[n], l["base"])]
    rest = {n: c for n, c in members.items() if n != drop and n not in above}
    stem = re.sub(r"-\d+$", "", name)
    new = next(n for n in (f"{stem}-{i}" for i in range(2, 1000)) if n not in lanes and not git("rev-parse", "-q", "--verify", f"refs/heads/{n}"))
    planned = plan(new, rest, True, None, l["gate"]) if rest else None
    why = f"run {ids} failed {' '.join(pkgs) or 'with no package named'}"
    change(drop, {"stage": "fixing", "gate": "", "next": "fix it, have the fix reviewed, and batch it again", "note": f"dropped from {name}: {why}"})
    for n in above:
        change(n, {"stage": "review", "gate": "", "next": f"batch it again with {drop}", "note": f"on {drop}, dropped from {name} with it"})
    change(name, {"stage": "stopped", "next": "", "note": f"lanes: {' '.join(members)}; failed, " +
                  (f"{new} goes without {' '.join([drop] + above)}" if rest else f"{' '.join([drop] + above)} dropped")})
    if planned:
        print(f"lane: {new} is {name} without {' and '.join([drop] + above)}; if it stops, fix what it says and run lane.py batch-drop {name} {drop} "
              "again", flush=True)
        build(new, rest, *planned, None)


# ---------------------------------------------------------------- the watchdog

HOUR = 3600
# Commands that end in seconds, and the scripts whose children they are watched as.
SHORT = re.compile(r"(?:\S*/)?(ssh|limactl (?:shell|start|stop|list)|gh (?!run watch)\S+|git(?: -[cC] \S+)* (?:push|fetch|pull|ls-remote))(?= |$)")
OURS = re.compile(rf"(?:{re.escape(STATE)}/(?:pipeline/)?|scripts/dev/|scripts/(?=land\.|mac-runners\.))([\w-]+\.(?:sh|py))")


def hung(lanes, procs):
    """A command that should end in seconds still runs after 10 minutes, under one of these scripts or left behind by one. An ssh to our
    machines counts whoever started it, but for boxrun.sh and the seed fleet, whose ssh lasts as long as the run."""
    for pid, (parent, age, cmd) in procs.items():
        m = SHORT.match(cmd)
        if not m or age < 600:
            continue
        above = []
        while parent in procs and parent > 1:
            above.append(procs[parent][2])
            parent = procs[parent][0]
        if m[1] == "ssh":
            hosts = [h for h in (ENV["box"], ENV["lap"], "lima-rs-") if h]
            if any("boxrun.sh" in c or "/fleet/fleet " in c for c in above) or above and SHORT.match(above[0]):  # git's own ssh is told as git
                continue
        else:
            hosts = [" rs-ci", " rs-test"]
        by = next((s[1] for s in map(OURS.search, above) if s), "")
        if by or any(h in cmd for h in hosts):
            yield f"{m[1]} {pid}", f"started by {by or ('no script of ours' if above else 'a script that is gone')}, has run for {age // 60} min: " \
                                   f"look, then kill {pid}"


def stuck_head(where, free, entries):
    """stuck_head returns the request at the head of a ledger's queue when it has waited 10 minutes and fits what is free."""
    m = re.search(r"free (\S+) cpu (\S+) GB", free)
    if not m:
        raise OSError(f"{where}: {free[:100] or 'no answer'}")
    waiting = [e for e in json.loads(entries) if e["state"] == "waiting"]
    head = min(waiting, key=lambda e: (not e.get("first"), e["since"]), default=None)
    # res prints whole GB.
    if head and time.time() - head["since"] > 600 and head["cpu"] <= float(m[1]) and (not head["mem"] or head["mem"] <= float(m[2]) - .5):
        return head


def ledger(lanes, procs):
    """The request first in line waits over 10 minutes though it fits, in the Mac's ledger or the box's, or boxrun.sh is refused where it fits."""
    def mac():
        free = run(f"{HOME}/.claude/bin/res", "ls")[1]
        with open(f"{os.environ.get('RES_DIR', HOME + '/.cache/claude-res')}/ledger.json") as f:
            return free, f.read()

    def box():
        return run(*SSH, ENV["box"], "~/runs/res ls | head -1; cat ~/.cache/claude-res/ledger.json")[1].partition("\n")[::2]
    for where, look in [("the Mac's ledger", mac)] + ([("the box's ledger", box)] if ENV["box"] else []):
        head = stuck_head(where, *look())
        if head:
            run("sleep", "45")  # a waiter asks again within 40 s of room
            again = stuck_head(where, *look())
            if again and again["pid"] == head["pid"]:
                yield where, f"'{head['name'][:60]}' has waited {ago(head['since'])} for {head['cpu']:g} cpu {head['mem']:g} GB, which are free: res ls"
    for path in glob.glob(f"{STATE}/runs/failed/.run.*"):
        with contextlib.suppress(OSError):  # the run ended
            if time.time() - os.path.getmtime(path) > 720:
                continue
            with open(path, errors="replace") as f:
                lines = [l for l in f if l.startswith("boxrun: ")]
            if any(re.search(r", waited \d+ s|dispatched to", l) for l in lines):
                continue
            refused = {}
            for l in lines:
                m = re.match(r"boxrun: (\S+) has no room for (\S+) cpu (\S+) GB: .* free (\S+) cpu (\S+) GB", l)
                if m:
                    need, has = (float(m[2]), float(m[3])), (float(m[4]), float(m[5]) - .5)
                    refused.setdefault(m[1], []).append(need[0] <= has[0] and need[1] <= has[1] and "held alone" not in l)
            for runner, fits in refused.items():
                if len(fits) > 2 and all(fits[-2:]):  # it says so once every 5 minutes
                    yield f"boxrun on {runner}", f"'{lines[0][8:68].strip()}' is refused for over 10 min though it fits: res ls there"


def quiet(lanes, procs):
    """A lane somebody works on shows no sign of life for an hour."""
    trees = worktrees()
    for n, l in lanes.items():
        if l["stage"] in WORKED:
            seen = life(l, trees.get(l["branch"], ""), procs, lane_trees(lanes, trees))
            if time.time() - max(seen, l["since"]) > HOUR:
                yield n, f"{l['stage']}, no sign of life for {ago(seen)}: ask its agent, or set its stage"


# Hours after it was sent that a gate may still run, or wait to land once it passed; in any other state half an hour. A gate on one that
# has not landed has 3 more.
PATIENCE = {"running": 3, "passed": 2}


def gates(lanes, procs):
    """A lane's gate failed, nothing waits to land it, or it has not landed for hours though its lander lives, which asks again for ever."""
    rc, out = run("git", "fetch", "-q", "origin", "main")
    if rc:
        raise OSError(f"git fetch: {out}")
    runs = runs_file()
    for n, l in lanes.items():
        if l["stage"] != "gate":
            continue
        if not l.get("gate"):
            yield n, f"at the gate, but the table names none: ship it, or lane.py set {n} gate=NAME"
            continue
        state = gate(l["gate"], runs)[1]
        waits = 3 if l.get("base") and not on_main(l["base"]) else 0
        if state.startswith("FAILED"):
            of = next((b for b, x in lanes.items() if x.get("members") and (b == n or n in x["members"]) and x.get("gate") == l["gate"]), "")
            yield n, f"gate/{l['gate']} {state}: " + (f"lane.py batch-drop {of} <the lane whose package failed>" if of else "fix it and ship again")
        elif state == "landed":
            continue
        elif landers(l["gate"], procs):
            if runs is not None and time.time() - l["since"] > HOUR * (PATIENCE.get(state.split()[0], .5) + waits):
                yield n, f"gate/{l['gate']} is {state}, not landed {ago(l['since'])} after it was sent: runs/land-{l['gate']}.log, and its runs on GitHub"
        elif state == "not pushed":
            yield n, f"gate/{l['gate']} never reached origin: ship it again"
        else:
            said = ""
            with contextlib.suppress(OSError):
                with open(f"{STATE}/runs/land-{l['gate']}.log") as f:
                    said = (f.read().strip().splitlines() or [""])[-1]
            yield n, f"gate/{l['gate']} is {state} and has no lander{said and f', whose last word was: {said}'}: lane.py lander {n}"


def requests(lanes, procs):
    """Under 1,000 of the hour's GitHub requests are left, by the headers of a real answer, a refusal's too (preempt.py's left_of says why)."""
    head = dict(re.findall(r"(?mi)^(x-ratelimit-\w+): (\d+)", run("gh", "api", "-i", f"repos/{REPO}")[1].lower()))
    left = int(head["x-ratelimit-remaining"])
    if left < 1000:
        yield "GitHub", f"{left} requests left until {time.strftime('%H:%M', time.localtime(int(head.get('x-ratelimit-reset', 0))))}: see what asks so often"


def jobs(lanes, procs):
    """A launchd job is not loaded, or made no pass for too long (loops.sh says which and when). Its own is for loops.sh status and the table."""
    out = run(f"{DEV}/loops.sh", "status", "fleet preempt health rs-ci rs-ci-res")[1]
    lines = [l.partition(": ") for l in out.splitlines()]
    if len(lines) != 5:
        raise OSError(f"loops.sh: {out[:200]}")
    yield from ((n, text) for n, _, text in lines if not text.startswith("ok"))


def watch(dry):
    lanes, procs, found, unread = read()["lanes"], processes(), {}, {}
    for case in hung, ledger, quiet, gates, requests, jobs:
        try:
            for who, text in case(lanes, procs):
                found[f"{case.__name__}\t{who}"] = text
        except Exception as e:  # a case that cannot look must not keep the others from looking, nor pass for a quiet one
            unread[case.__name__] = f"{type(e).__name__}: {e}"[:200].replace("\n", " ")
    now = time.time()
    with table() if not dry else contextlib.nullcontext(read()) as t:
        w = t.setdefault("watch", {"open": {}, "unread": {}})
        w["unread"] = {c: [w["unread"].get(c, [now])[0], why] for c, why in unread.items()}
        found |= {f"unread\t{c}": f"could not look since {ago(at)} ago: {why}" for c, (at, why) in w["unread"].items() if now - at > HOUR}
        lines = []
        for key, text in found.items():
            f = w["open"].setdefault(key, {"since": now, "told": 0})
            if now - f["told"] > 24 * HOUR:
                lines.append((key, text if f["since"] == now else f"still, since {ago(f['since'])}: {text}"))
                f["told"] = now
            f["text"] = text
        for key in [k for k in w["open"] if k not in found and k.split("\t")[0] not in unread]:
            lines.append((key, f"cleared after {ago(w['open'].pop(key)['since'])}"))
        w["at"] = now
        for n, l in t["lanes"].items():
            if not dry and "gates" not in unread and l["stage"] == "gate" and l.get("gate") and gate(l["gate"], None)[1] == "landed":
                l.update(stage="landed", since=now)
                l.pop("next", None)
                log(f"{n}: gate/{l['gate']} landed")
        if not dry:
            with open(FINDINGS, "a") as f:
                f.writelines(f"{time.strftime('%Y-%m-%dT%H:%M:%S%z')}\t{k}\t{' '.join(x.split())}\n" for k, x in lines)
    show_findings({"watch": w})


def show_findings(t):
    w = t.get("watch", {"open": {}, "unread": {}, "at": 0})
    for key, f in w["open"].items():
        print(f"STUCK {ago(f['since'])} {key.replace(chr(9), ', ')}: {f['text']}")
    for c, (at, why) in w["unread"].items():
        print(f"NOT READ {ago(at)} {c}: {why}")
    silent = time.time() - w["at"] > HOUR / 2
    print("WATCHDOG: " + ("has never run" if not w["at"] else f"SILENT, last pass {ago(w['at'])} ago" if silent else f"last pass {ago(w['at'])} ago")
          + (": scripts/dev/loops.sh status" if silent else f", {len(w['open'])} open"))


# ---------------------------------------------------------------- the commands

def show(everything):
    t, runs, trees, procs = read(), runs_file(), worktrees(), processes()
    live, others = {}, lane_trees(t["lanes"], trees)
    rows = [("LANE", "STAGE", "SINCE", "LIFE", "TIP", "GATE", "BRANCH", "WORKTREE", "NEXT", "NOTE")]
    for n, l in t["lanes"].items():
        if l["stage"] in ENDED and time.time() - l["since"] > 86400 and not everything:
            continue
        path = trees.get(l["branch"], "")
        state = f"{l['gate']}: {gate(l['gate'], runs)[1]}" if l.get("gate") else "-"
        if l["stage"] not in ENDED and not state.endswith(": landed"):
            live[n] = l
        rows.append((n, l["stage"] + " by hand" * bool(l.get("by_hand")), ago(l["since"]), ago(life(l, path, procs, others)) if l["stage"] in WORKED else "-",
                     git("rev-parse", "--short=9", l["branch"], "--").split("\n")[0] or "none", state, l["branch"],
                     os.path.basename(path) or "none", l.get("next") or "-", l.get("note") or "-"))
    widths = [max(len(r[i]) for r in rows) for i in range(len(rows[0]) - 1)] + [0]
    for r in rows:
        print("  ".join(c.ljust(w) for c, w in zip(r, widths)).rstrip())
    for line in overlaps(live, everything):
        print("OVERLAP: " + line)
    if runs is None:
        print("GATE: no answer from GitHub for over 10 minutes, so a gate's state may be old")
    show_findings(t)


def change(name, pairs):
    """change sets a lane's values and logs them."""
    with table() as t:
        l = t["lanes"].setdefault(name, {"branch": name, "stage": "building", "since": time.time()})
        for k, v in pairs.items():
            if k == "stage" and l["stage"] != v:
                l["since"] = time.time()
                l.pop("by_hand", None)
            if k == "gate":
                l.pop("base", None)  # of the gate before, which ship chose
            l[k] = v
            if not v:
                l.pop(k)
        l.setdefault("branch", name)
        log(f"{name}: " + " ".join(f"{k}={v}" for k, v in pairs.items()))


def set_(name, args):
    by_hand = "--by-hand" in args
    args = [a for a in args if a != "--by-hand"]
    pairs = dict(a.split("=", 1) for a in args if "=" in a)
    if not re.fullmatch(r"[A-Za-z0-9._-]+", name) or len(pairs) != len(args) or set(pairs) - {"stage", "next", "note", "gate", "branch"} \
            or pairs.get("stage", "building") not in STAGES or by_hand and pairs.get("stage") != "landed":
        sys.exit(__doc__)
    l = read()["lanes"].get(name)
    if pairs.get("stage") == "landed" and not by_hand:
        now = {"branch": name} | (l or {}) | pairs
        git("fetch", "-q", "origin", "main")
        tips = [git("rev-parse", "-q", "--verify", ref) for ref in (f"refs/heads/{now['branch']}", f"refs/remotes/origin/gate/{now.get('gate')}")]
        if not any(on_main(sha) for sha in tips if sha):
            sys.exit(f"lane: origin/main holds neither {now['branch']} nor its gate: if it landed in another form, add --by-hand")
    if not l:
        print(f"lane: {name} is new")
    change(name, pairs | ({"by_hand": True} if by_hand else {}))


def main(a):
    if a in ([], ["--all"]):
        show(bool(a))
    elif a == ["free"]:
        free()
    elif a[0] == "set" and len(a) > 2:
        set_(a[1], a[2:])
    elif a[0] == "ship" and len(a) in (4, 6) and a[2] == "--reviewed" and a[4:5] in ([], ["--on"]):
        ship(a[1], a[3], (a[5:] or [None])[0])
    elif a[0] == "batch" and len(a) > 2:
        args, on = a[2:], None
        if "--on" in args and args.index("--on") + 1 < len(args):
            on = args.pop(args.index("--on") + 1)
            args.remove("--on")
        specs = [x for x in args if ":" in x]
        if not specs or set(args) - set(specs) - {"--force", "--dry"}:
            sys.exit(__doc__)
        batch(a[1], specs, "--force" in args, "--dry" in args, on)
    elif a[0] == "batch-drop" and a[3:] in ([], ["--force"]) and len(a) >= 3:
        batch_drop(a[1], a[2], len(a) == 4)
    elif a[0] == "lander" and len(a) == 2:
        lander(a[1])
    elif a in (["watch"], ["watch", "--dry"]):
        watch(len(a) == 2)
    else:
        sys.exit(__doc__)


if __name__ == "__main__":
    main(sys.argv[1:])
