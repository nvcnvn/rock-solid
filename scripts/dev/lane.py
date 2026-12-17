#!/usr/bin/env python3
"""lane.py: the table of the work under way, a line a lane (a branch and who works on it).
  lane.py [--all]               the table, the paths two lanes both touch, and what waits for someone; --all: lanes ended over a day ago and every
                                such path too
  lane.py set LANE KEY=VALUE... changes a line, or adds it: stage (building review fixing gate landed stopped), next, note, gate (the
                                name after gate/ of the branch that carries it), branch (default: LANE); an empty value clears one.
                                stage=landed only when origin/main holds the branch or its gate; --by-hand says it landed in another
                                form, and the table shows that somebody said so
  lane.py free                  open checklist items, and which of them name a path a lane works on
Typed: the stage, the next step, the note. Read: the worktree, the tip and the last sign of life (git, wt-guard's claims, the owning
agents' transcripts, a process that runs in the worktree), the gate's state (the file of runs ghrun.sh's waiters share) and whether it
landed (origin/main as last fetched). The paths a lane plans to touch are lanes/<branch>.txt in the state folder, one a line, with `note: <other
branch> <path> ...` for an overlap that was looked at. The table is lanes.json there, its log runs/lanes.log."""
import contextlib, fcntl, glob, json, os, re, subprocess, sys, time

DEV = os.path.dirname(os.path.abspath(__file__))
ENV = dict(l.split("=", 1) for l in subprocess.run([f"{DEV}/env.sh"], capture_output=True, text=True, check=True).stdout.splitlines())
MAIN, STATE, REPO = ENV["main"], ENV["state"], ENV["repo"]
HOME = os.path.expanduser("~")
TABLE, LOG, RUNS = f"{STATE}/lanes.json", f"{STATE}/runs/lanes.log", f"{STATE}/runs/gh-runs.json"
STAGES = ("building", "review", "fixing", "gate", "landed", "stopped")
WORKED, ENDED = STAGES[:3], STAGES[4:]
os.environ["PATH"] += ":/usr/sbin:/sbin"  # launchd's jobs lack them: lsof, sysctl
os.environ["GIT_SSH_COMMAND"] = "ssh -o BatchMode=yes -o ConnectTimeout=10" + (f" -i {ENV['key']} -o IdentitiesOnly=yes" if ENV["key"] else "")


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
        pid, ppid, age, cmd = (l.split(None, 3) + [""])[:4]
        days, _, clock = age.rpartition("-")
        secs = 0
        for part in clock.split(":"):
            secs = secs * 60 + int(part)
        out[int(pid)] = (int(ppid), secs + 86400 * int(days or 0), cmd)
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
    # One commit may have two gates, a second try's beside the first's: the runs are the branch's, as land.sh reads them.
    def ours(r):
        return r["head_sha"] == sha and r.get("head_branch") == f"gate/{name}"
    mine = [r for r in runs or [] if ours(r)]
    if runs is not None and not any(r["path"].endswith("/gate.yml") for r in mine):
        with contextlib.suppress(ValueError):
            mine = [r for r in json.loads(run("gh", "api", f"repos/{REPO}/actions/runs?head_sha={sha}&per_page=100")[1])["workflow_runs"] if ours(r)]
    last = {os.path.basename(r["path"])[:-4]: r for r in sorted(mine, key=lambda r: r["id"])}
    if "gate" not in last:
        return sha, "unknown"
    bad = [w for w, r in last.items() if r["status"] == "completed" and r["conclusion"] not in ("success", "skipped")]
    if bad:
        return sha, "FAILED " + " ".join(sorted(bad))
    left = [w for w, r in last.items() if r["status"] != "completed"]
    return sha, "running " + " ".join(sorted(left)) if left else "passed"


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


def change(name, pairs):
    """change sets a lane's values and logs them."""
    with table() as t:
        l = t["lanes"].setdefault(name, {"branch": name, "stage": "building", "since": time.time()})
        for k, v in pairs.items():
            if k == "stage" and l["stage"] != v:
                l["since"] = time.time()
                l.pop("by_hand", None)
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
    else:
        sys.exit(__doc__)


if __name__ == "__main__":
    main(sys.argv[1:])
