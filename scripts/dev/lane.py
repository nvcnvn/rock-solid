#!/usr/bin/env python3
"""lane.py: the table of the work under way, a line a lane (a branch and who works on it).
  lane.py [--all]               the table, the paths two lanes both touch, and what waits for someone; --all: lanes ended over a day ago and every
                                such path too
  lane.py set LANE KEY=VALUE... changes a line, or adds it: stage (building review fixing gate landed stopped), next, note, cloud (the
                                branch its cloud session pushes to), gate (the
                                name after gate/ of the branch that carries it), branch (default: LANE); an empty value clears one.
                                stage=landed only when origin/main holds the branch or its gate; --by-hand says it landed in another
                                form, and the table shows that somebody said so
  lane.py free                  open checklist items, and which of them name a path a lane works on
  lane.py ready LANE COMMIT [--unchecked REASON]
                                its review passed at COMMIT, refused as ship refuses a tip that differs from it by more than a rebase, or whose
                                models or Go code the gate would be the first to check; a later change of stage clears it
  lane.py plan [--go]           where the ready lanes gate, oldest first, and why: a protocol lane (one that changes models/) alone, the rest in
                                batches of up to 4 with no package shared. A lane joins the queue's last gate only while it is a batch that
                                has started no job, with room and no package shared (it is built anew and its runs cancelled), else a gate
                                of its own after it; nothing started and no other gate in the queue changes. --go sends them by ship and batch
  lane.py ship LANE --reviewed COMMIT [--on main|GATE] [--unchecked REASON]
                                sends a reviewed branch to the gate: a clean tree, rebased if need be onto the gate in flight (or onto GATE, or
                                main), no private value, lint, pushed as gate/<lane>, its lander started, and the required runs the push left
                                out. It stops at the first that fails; run again after it was cut short, it finishes. COMMIT is a commit's id, of 7 digits or more. Refused unless the tip is COMMIT
                                or differs from it by a rebase alone (an empty range-diff), or when it holds commits of a lane that has not shipped,
                                or changes models/ and a ci or negative configuration it affects has no pass the gate would skip on: it names them
                                and the pregate.sh command that runs them; or when it changes Go code or holds another lane's commits, and
                                pregate.sh --full has not passed at COMMIT, or at the tip before or after ship's rebase, and the passes on record
                                leave a check of it open at the tip (pregate.sh --left), those a cloud session's report names among them; or when it changes Go
                                code, or testdata, an embedded file or scripts/seeds.sh that a seeded test is planned for, and no round.sh, the random
                                seeds the gate does not run, counts for it: one recorded at one of those, or at a commit of its branch that
                                differs in no such path, and not once main has new Go code in a package it touches. A round of a stack's top
                                says nothing of the lanes under it. --unchecked goes past all of it but a merge, which no check reads, and the
                                lane's note keeps the reason
  lane.py batch NAME LANE:COMMIT... [--force] [--dry] [--on main|GATE]
                                one gate for several reviewed lanes: each lane's own commits, cherry-picked onto the base ship would pick, on a
                                branch and worktree NAME, shipped as ship does; the lanes turn gate (and landed) with it. Refused: a lane not at
                                its reviewed COMMIT, one that ship would ask a pregate.sh --full or a round.sh of (the batch itself needs
                                neither), a protocol lane (one that changes models/), two lanes that touch one package unless
                                --force. --dry: the checks and the commits, and nothing made; --on as ship's
  lane.py batch-drop NAME LANE [--force]
                                after NAME's gate failed: which lanes touch the packages that failed; LANE goes back to fixing and NAME-2, the
                                batch without it and the lanes stacked on it, ships. Refused when no lane touches them, or LANE does not,
                                unless --force. After a rebuild that stopped, run it again
  lane.py fetch cloud/NAME      takes what a cloud session pushed there as lane NAME, without its CLOUD-REPORT.md, which goes to cloud-NAME.md in the
                                state folder; the stage turns review once the report is there. Again: the commits that are new. Refused when
                                both sides added some. On starting the session: lane.py set NAME cloud=cloud/NAME, so the table shows its pushes
  lane.py reports               takes in every report of a cloud session that nobody took in, as cloudwait.sh asks every 90 s: its text goes to
                                cloud-NAME.md, the lanes of its branch turn to review, and a line says so. Commits are left to fetch. One that starts
                                with RUNNING is no report yet; one whose commits main or a lane's branch has already was taken in by hand
  lane.py publish LANE          pushes the lane's commits as a new branch cloud/base-LANE, after the private check, for a cloud session to start on
  lane.py restack LANE [LANE|gate/NAME|main]
                                moves the lane's own commits onto what it stands on (fetch and restack record that), after that was rebased or
                                changed, or onto the one named; a ready lane whose commits it left unchanged stays ready
  lane.py lander LANE           starts the lander of the lane's gate again, after one that died
  lane.py watch [--dry]         looks for what is stuck, every 10 minutes from night-dispatch.sh; it stops and restarts nothing. Each new finding is
                                a line of findings.tsv in the state folder (time, case, lane or program, what to look at), again after a day,
                                and once more when it clears; the open ones are in the table. --dry: says what it finds, and writes nothing
  lane.py listen                prints what is open, waits for the next new finding, prints it and ends: run it in the background, and again after
                                each. Findings that came while nobody listened end it at once. While none is alive, every command that changes or
                                shows the lanes says so at its end (not in a lane's own session), and the user gets a notification of what stood 30 minutes
Typed: the stage, the next step, the note. Read: the worktree, the tip and the last sign of life (git, wt-guard's claims, the owning
agents' transcripts, a process that runs in the worktree), the gate's state (the file of runs ghrun.sh's waiters share) and whether it
landed (origin/main as last fetched). The paths a lane plans to touch are lanes/<branch>.txt in the state folder, one a line, with `note: <other
branch> <path> ...` for an overlap that was looked at. The table is lanes.json there, its log runs/lanes.log."""
import contextlib, fcntl, glob, json, os, re, shlex, signal, subprocess, sys, tempfile, time

import gatecause, modelpass, opscheck, poll
from machines import machines

DEV = os.path.dirname(os.path.abspath(__file__))
ENV = dict(l.split("=", 1) for l in subprocess.run([f"{DEV}/env.sh"], capture_output=True, text=True, check=True).stdout.splitlines())
MAIN, STATE, REPO = ENV["main"], ENV["state"], ENV["repo"]
HOME = os.path.expanduser("~")
MACHINES = machines(ENV)
TABLE, LOG, FINDINGS = f"{STATE}/lanes.json", f"{STATE}/runs/lanes.log", f"{STATE}/findings.tsv"
STAGES = ("building", "review", "fixing", "gate", "landed", "stopped")
WORKED, ENDED = STAGES[:3], STAGES[4:]
os.environ["PATH"] += ":/usr/sbin:/sbin"  # launchd's jobs lack them: lsof, sysctl
SSH = ENV["ssh"].split() + ["-o", "BatchMode=yes", "-o", "ConnectTimeout=10"]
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


def pushed(branch):
    """pushed returns the commit of a branch on origin, as last fetched, or ''."""
    return git("rev-parse", "-q", "--verify", f"refs/remotes/origin/{branch}")


def in_cloud(lane):
    """in_cloud says whether a cloud session works on the lane: one that was fetched with its report has ended."""
    return bool(lane.get("cloud")) and not lane.get("reported")


def works_on(session, lanes):
    """works_on returns the lanes a session's name says it works on: poolfix2-fix and review-poolfix2 on poolfix2, and review-poolfix3 too while
    no lane has that name."""
    of = session if session in lanes else re.sub(r"^review-|-fix\d*$", "", session)
    return [of] if of in lanes else [n for n in lanes if of != session and n.rstrip("0123456789") == of.rstrip("0123456789")]


def session_trees(name, lanes):
    """session_trees returns the worktrees of the sessions that session.sh started for the lane."""
    out = set()
    for f in glob.glob(f"{STATE}/runs/sessions/*{glob.escape(name.rstrip('0123456789'))}*.env"):
        if name in works_on(os.path.basename(f)[:-4], lanes):
            with contextlib.suppress(OSError), open(f) as e:
                out |= {l[9:].strip() for l in e if l.startswith("worktree=")}
    return out


def life(lane, path, procs, others, more=()):
    """life returns when the lane last showed a sign of life, in its worktree, one of more, its sessions', or one named after these
    (<worktree>-review), unless that one is another lane's: others are the worktrees of them all. Of a cloud session at work it is the last push
    to its branch, to one it went on in (cloud/x-b after cloud/x) or to a review's of it, whatever goes on here."""
    tops = {t for t in (path, *more) if t}

    def under(p, top):
        return p == top or p.startswith(top + "-")

    def ours(p):
        return any(under(p, t) and not any(under(p, o) for o in others if o != t and under(o, t)) for t in tops)
    if in_cloud(lane):
        of = re.sub("-[a-z]$", "", lane["cloud"])
        refs = (f"refs/remotes/origin/{r}" for r in (of, of + "-?", of.replace("cloud/", "cloud/review-", 1) + "*"))
        return max(map(int, git("for-each-ref", "--format=%(committerdate:unix)", *refs).split()), default=0)
    seen = [int(git("log", "-1", "--format=%ct", lane["branch"], "--") or 0)]
    with contextlib.suppress(OSError):  # the passes pregate.sh and round.sh record
        seen.append(os.path.getmtime(f"{STATE}/runs/pregate/{lane['branch'].replace('/', '-')}.tsv"))
    if not tops:
        return max(seen)
    with contextlib.suppress(OSError, ValueError):
        with open(f"{HOME}/.cache/wt-guard/claims.json") as f:
            for wt, c in json.load(f).items():
                if ours(wt):
                    seen += [c["at"]] + [os.path.getmtime(t) for t in glob.glob(f"{os.path.dirname(STATE)}/*/subagents/agent-{c['owner']}.jsonl")]
    # A lane's own session and its sub-agents write under a folder named after the worktree it started in.
    for top in tops:
        for t in glob.glob(f"{os.path.dirname(os.path.dirname(STATE))}/{re.sub('[^A-Za-z0-9]', '-', top)}/**/*.jsonl", recursive=True):
            with contextlib.suppress(OSError):
                seen.append(os.path.getmtime(t))
    if time.time() - max(seen) > 3600:
        # An agent that waits for a run writes nothing. A process over 3 hours old is no sign, it may hang, but for a run placed or booked
        # by our tools, which may wait that long for its turn, beside the live session it belongs to.
        pid, session, placed = 0, False, False
        for l in run("lsof", "-a", "-d", "cwd", "-u", str(os.getuid()), "-Fpn")[1].splitlines():
            if l[:1] == "p":
                pid = int(l[1:])
            elif l[:1] == "n" and any(ours(re.match(re.escape(os.path.dirname(t)) + "/[^/]*|", l[1:])[0]) for t in tops):
                _, age, cmd = procs.get(pid, (0, 1e9, ""))
                session |= bool(re.match(r"(\S*/)?claude( |$)", cmd))
                placed |= bool(re.match(r"\S*sh \S*(boxrun|tryrun|deeprun)\.sh |\S*[Pp]ython\S* \S*/res run ", cmd))
                if age < 3 * 3600 or session and placed:
                    return time.time()
    return max(seen)


def lane_trees(lanes, trees):
    """lane_trees returns the worktrees of the lanes not ended, trees being what worktrees returns."""
    return [trees[l["branch"]] for l in lanes.values() if l["stage"] not in ENDED and l["branch"] in trees]


def ridden(name, lanes):
    """ridden returns the lanes not ended whose branch holds every commit of this one's, by its patch, a cloud session's report aside: the stacks
    it goes to the gate in. Not one it was just put on and has added nothing to."""
    def tip(l):
        return next(filter(None, (git("rev-parse", "-q", "--verify", f"{r}{l['branch']}") for r in ("refs/heads/", "refs/remotes/origin/"))), "")
    l = lanes[name]
    mine = tip(l)
    for n, o in lanes.items():
        if n == name or o["stage"] in ENDED:
            continue
        if o["branch"] == l["branch"]:
            yield n
        elif mine and (sha := tip(o)) and git("rev-list", "-1", mine, "^origin/main") and (not reflog(l["branch"]) or made_on(l["branch"], mine)):
            rc, left = run("git", "cherry", sha, mine)
            own = [x[2:] for x in left.splitlines() if x[0] == "+"]
            if not rc and (not own or set(git("show", "--format=", "--name-only", *own).splitlines()) == {REPORT}):
                yield n


def on_main(sha):
    """on_main says whether main holds the commit, or each of its commits rebased, as land.sh lands a gate over tidy commits. One that was
    reverted later still counts."""
    if run("git", "merge-base", "--is-ancestor", sha, "origin/main")[0] == 0:
        return True
    left = git("cherry", "origin/main", sha)
    return bool(left) and "+" not in {l[0] for l in left.splitlines()}


def runs_file():
    """runs_file returns GitHub's runs from poll.py's file: the newest, those under way and the gates of 4 days, or None while it is old."""
    try:
        return poll.read(ENV)["runs"]
    except poll.Old:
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


def failed_runs(name, sha, runs):
    """failed_runs returns the newest runs of gate/<name> at sha that ended without a pass."""
    return [r for r in gate_runs(name, sha, runs).values() if r["status"] == "completed" and r["conclusion"] not in ("success", "skipped")]


def gate_runs(name, sha, runs):
    """gate_runs returns the newest run of each workflow on gate/<name> at sha, {workflow: run}."""
    # One commit may have two gates, a second try's beside the first's: the runs are the branch's, as land.sh reads them.
    def ours(r):
        return r["head_sha"] == sha and r.get("head_branch") == f"gate/{name}"
    mine = [r for r in runs or [] if ours(r)]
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


def same(reviewed, tip, onto, was=None):
    """same returns nothing when tip is reviewed or a rebase of it that changed no commit, else how the two differ. onto is what tip goes
    on, and was what reviewed went on, when that is another; a reviewed commit that onto holds already, as it landed meanwhile, may be gone."""
    if reviewed == tip:
        return ""
    was = was or onto
    merges = must("rev-list", "--merges", tip, reviewed, f"^{onto}", f"^{was}")
    if merges:
        return f"a merge, which a range-diff leaves out: {merges[:9]}"
    diff = must("range-diff", "--no-color", "--abbrev=40", f"{was}..{reviewed}", f"{onto}..{tip}", timeout=300)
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
    old, now = files(reviewed), files(tip)
    odd += [f"file {f}" for f in sorted({l[2] for l in stat if l[:2] == ["-", "-"]} | set(new)) if old.get(f) != now.get(f)]
    return "\n".join(odd)


def ancestor(a, b):
    return run("git", "merge-base", "--is-ancestor", a, b)[0] == 0


def passed_by(sha):
    """passed_by says whether main moved past a gate at sha: it holds a commit the gate has not, of more than tidy files, so land.sh refuses it."""
    rc, out = run(f"{DEV}/../tidy.sh", "--commits", sha, "origin/main")
    return stop(f"tidy.sh cannot tell what main has that {sha[:9]} lacks: {out}") if rc > 1 else rc == 1


def in_flight(lanes, runs):
    """in_flight returns the gates that may still land, {name: commit}: the table's, and any gate/ branch with a gate run under way, less
    those on a gate that failed and those main moved past."""
    last = {r["head_branch"][5:]: r for r in sorted(runs, key=lambda r: r["id"])
            if r["path"].endswith("/gate.yml") and (r.get("head_branch") or "").startswith("gate/")}
    names = {l["gate"] for l in lanes.values() if l["stage"] == "gate" and l.get("gate")}
    retired = {l["gate"] for l in lanes.values() if l["stage"] == "stopped" and l.get("gate")} - names
    states = {n: gate(n, runs) for n in names | {n for n, r in last.items() if r["status"] != "completed"} - retired}
    good = {n: sha for n, (sha, state) in states.items() if sha and state != "landed" and not state.startswith("FAILED") and not passed_by(sha)}
    failed = {sha for sha, state in states.values() if state.startswith("FAILED")} | \
             {r["head_sha"] for r in last.values() if r["status"] == "completed" and r["conclusion"] != "success"}
    failed = [f for f in failed - set(good.values()) if not on_main(f)]
    return {n: sha for n, sha in good.items() if not any(ancestor(f, sha) for f in failed)}


def reflog(branch):
    return git("reflog", "show", "--format=%H %gs", f"refs/heads/{branch}", "--").splitlines()


def made_on(branch, sha):
    """made_on says whether a commit, rather than a checkout or a reset, put the branch at sha."""
    return any(re.match(rf"{sha} (commit|cherry-pick|am|revert|rebase)\b", l) for l in reflog(branch))


def patch_ids(commits):
    """patch_ids returns {commit: patch id}, the same id for a commit and its rebased copy, without the commits that change nothing."""
    if not commits:
        return {}
    rc, out = run("bash", "-o", "pipefail", "-c", 'git log -p --no-walk --format="commit %H" "$@" -- | git patch-id --stable', "_", *commits, timeout=300)
    if rc:
        stop(f"git patch-id failed: {out}")
    ids = {c: p for p, c in (l.split() for l in out.splitlines())}
    return {c: ids[c] for c in commits if c in ids}


def patches(commits):
    return set(patch_ids(commits).values())


def copied(branch, sha):
    """copied says whether a commit made on the branch has sha's patch: a rebase leaves the copies below its last out of the reflog."""
    made = {l[:40] for l in reflog(branch) if re.match(r"\S+ (commit|cherry-pick|am|revert)\b", l)}
    return bool(patches([sha]) & patches(made))


def stands(l):
    """stands returns what the table says the lane stands on, {"name": a lane or gate/<name>, "at": the commit}, unless the lane left it since."""
    on = l.get("on")
    return on if on and ancestor(on["at"], f"refs/heads/{l['branch']}") else None


def beneath(lanes, name, tip, base):
    """beneath returns the lanes not ended whose commits the tip holds and base does not: their review is not this lane's. Where two branches
    part, the commits below are the one's that made the last of them, so a lane stacked on this one is not beneath it, not even when a
    reset put this one at its tip, which its reflog does not show as made here. A commit neither made by that id, as after a rebase of a stack
    and an amend of its last, is this one's when it made a commit with the same patch and the other did not: that a rebase of this one made it
    says nothing, as a rebase carries the commits of the lanes below too. A batch is never beneath: its commits are its members' picks, and a
    pick made in the second of its lane's own commit is that commit.
    What the table says the lane stands on needs no such guess, and is told also after it was rebuilt without those commits. After
    a rebase by hand the record still says which commits to look for, by their patch."""
    mine = lanes[name]["branch"]
    left, on = lanes[name].get("on"), stands(lanes[name])
    unshipped = {c[2:] for c in must("cherry", base, left["at"]).splitlines() if c[0] == "+"} if left else set()
    if on and unshipped:
        low = lanes.get(on["name"])
        yield on["name"] if low and ancestor(on["at"], f"refs/heads/{low['branch']}") else \
            f"{on['name']} as it was at {on['at'][:9]} (lane.py restack {name})"
    elif unshipped and unshipped & {c[2:] for c in must("cherry", tip, left["at"]).splitlines() if c[0] == "-"}:
        yield f"{left['name']} as it was at {left['at'][:9]}, rebased by hand (lane.py restack {name})"
    for n, l in lanes.items():
        if on and n == on["name"]:
            continue
        part = git("merge-base", tip, f"refs/heads/{l['branch']}") if l["stage"] not in ENDED and l["branch"] != mine and not l.get("members") else ""
        # Main's own commits are no lane's, and base may lack some: a gate lands over new tidy ones.
        if part and set(must("rev-list", part, "^origin/main").split()) & {c[2:] for c in must("cherry", base, part).splitlines() if c[0] == "+"} and \
                (made_on(l["branch"], part) or part != tip and not made_on(mine, part)
                 and (copied(l["branch"], part) or not copied(mine, part))):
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
    print(f"lane: the lander runs; its log is {path}", flush=True)
    # A branch whose commits were pushed before starts no workflow that has a path filter; land.sh would see that only once its base landed.
    rc, out = run(f"{DEV}/../land.sh", "--start", l["gate"], l["base"], timeout=600)
    print(out if not rc else f"lane: the gate's other runs were not started, which land.sh does once its base landed: {out}")


def commit_id(reviewed):
    """commit_id returns the full id of a reviewed commit named by its id."""
    full = git("rev-parse", "-q", "--verify", f"{reviewed}^{{commit}}")
    # A name is whatever it points at now, the tip most of all.
    if not re.fullmatch("[0-9a-f]{7,40}", reviewed) or full and not full.startswith(reviewed):
        stop(f"--reviewed takes the id of the commit that was reviewed, 7 digits or more, not the name {reviewed}")
    return full or stop(f"there is no commit {reviewed}")


REPORT = "CLOUD-REPORT.md"  # a cloud session's, which never lands
CLOUD = "+refs/heads/cloud/*:refs/remotes/origin/cloud/*"


def need_hosts():
    if not os.access(ENV["hosts"], os.R_OK):
        stop(f"no private file {ENV['hosts']}, without which the private check looks for keys and tokens alone: scripts/dev/README.md has its format")


def fetch():
    all_ = "fetch", "-q", "origin", "+refs/heads/main:refs/remotes/origin/main", "+refs/heads/gate/*:refs/remotes/origin/gate/*", CLOUD
    rc, out = run("git", *all_, timeout=180)
    if "cannot lock ref" in out or "remote prune" in out:
        # A cloud/a deleted at GitHub is in the way of a new cloud/a/b, in the words of other gits and of the Mac's 2.54. Pruned only then: a lane may stand on a base that is gone there.
        must("fetch", "-q", "--prune", "origin", CLOUD, timeout=180)
        rc, out = run("git", *all_, timeout=180)
    if rc:
        stop(f"git fetch failed: {out}")


def no_report(name, files):
    if REPORT in files:
        stop(f"a commit of {name} holds {REPORT}, which never lands: take it out (git rebase -i), and lane.py fetch reads it from the cloud branch")


def stacked(name, tip, base):
    """stacked returns the branches of other lanes, ended ones too, that end within what tip holds and base does not."""
    lanes = read()["lanes"]
    others = {l["branch"] for n, l in lanes.items() if n != name} - {lanes[name]["branch"]}
    inside = git("for-each-ref", "--format=%(refname:lstrip=2)", f"--merged={tip}", f"--no-merged={base}", "refs/heads").split()
    return sorted(b for b in others & set(inside) if must("cherry", base, b, f"{b}^").startswith("+"))


def no_merge(name, tip, base):
    """no_merge stops for a lane that holds a merge: what was edited in the merge itself is in no commit's files, so no check would ask for it."""
    if merges := must("rev-list", "--merges", tip, f"^{base}"):
        stop(f"{name} holds a merge, whose own edits no check here reads and a rebase or a cherry-pick drops: rebase it without: {merges[:9]}")


def passes(what):
    """passes returns the commits at which a pregate.sh --full ("full") or a round.sh ("round") passed, {commit: the files, one a branch, that say so}. A
    round that found failures of the change's own ("round-owes") takes back the rounds before it on that branch, a "round-part" too."""
    out = {}
    for p in glob.glob(f"{STATE}/runs/pregate/*.tsv"):
        mine = set()
        with open(p) as f:
            for l in f:
                if l.startswith(f"{what}\t"):
                    mine.add(l.split("\t")[1].strip())
                elif l.startswith(f"{what.split('-')[0]}-owes\t"):
                    mine.clear()
        for c in mine:
            out.setdefault(c, set()).add(os.path.basename(p))
    return out


def left(path):
    """left returns the checks but lint of pregate.sh --full that the passes on record leave open at a worktree's HEAD, or None when it cannot say."""
    rc, out = run(f"{DEV}/pregate.sh", "--left", cwd=path, timeout=600)
    return None if rc else [l for l in out.splitlines() if not l.startswith("pregate: no change")]


def cloud_pass(config, tip):
    """cloud_pass says whether a cloud session's report has a pass of a model configuration, at a commit with the files its check reads as they are at tip."""
    reads = [f"models/{config.split('/')[0]}/*.tla", f"models/{config}", "scripts/models.sh"]
    for p in glob.glob(f"{STATE}/runs/pregate/*.tsv"):
        with open(p) as f:
            for l in (l.rstrip("\n").split("\t") for l in f if l.startswith(f"model {config}\t")):
                if len(l) > 5 and l[5].startswith("cloud/") and run("git", "diff", "--quiet", l[1], tip, "--", *reads)[0] == 0:
                    return True
    return False


def is_go(path):
    return path.endswith(".go") or os.path.basename(path) in ("go.mod", "go.sum")


def seeded(files):
    """seeded returns the files that can change what a seeded test does: Go code, and what tests read beside it or list their seeds in."""
    return {f for f in files if is_go(f) or "/testdata/" in f or f == "scripts/seeds.sh" or f.startswith(("internal/", "cmd/", "tools/", "third_party/"))}


def needs_round(tip, files, base, path):
    """needs_round says whether the change asks for a round: always for Go code, else when the gate's plan has a seeded test for its files."""
    if any(map(is_go, files)):
        return True
    if not (files := seeded(files)):
        return False
    with tempfile.TemporaryDirectory() as d:
        with open(f"{d}/changed", "w") as f:
            f.write("".join(f"{x}\n" for x in sorted(files)))
        with open(f"{d}/seeds.diff", "w") as f:
            f.write(must("diff", "-U0", git("merge-base", base, tip), tip, "--", "scripts/seeds.sh") + "\n")
        rc, out = run("env", "EVENT=pull_request", f"CHANGED_FILE={d}/changed", f"SEEDS_DIFF={d}/seeds.diff", "GITHUB_STEP_SUMMARY=/dev/null",
                      "scripts/gate-plan.sh", "--seeds", cwd=path, timeout=300)
    # No plan is no reason to go without: round.sh makes its own, and says at once when it holds nothing.
    return rc != 0 or '"units"' in out


def reseeds(differs, path):
    """reseeds returns the packages whose seeded tests a fix of test files alone reaches, "" for none, or "all" when differs holds anything else or it can't tell."""
    with tempfile.NamedTemporaryFile("w") as f:
        f.write("".join(f"{x}\n" for x in sorted(differs)))
        f.flush()
        rc, out = run(f"{DEV}/../gate-keep.sh", "--seeded", f.name, cwd=path, timeout=300)
    return "all" if rc else " ".join(out.split())


def no_round(name, branch, tip, files, was, base, path=MAIN):
    """no_round says why no recorded round counts for the lane at tip, whose commits change files, or nothing when one does. It counts at tip, at
    one of was, which a rebase alone sets apart, or at a commit of the branch where the lane differs from tip in no path a seeded test may read. A
    whole one counts too where only test files differ that reach no seeded test (gate-keep.sh), and round.sh's part of one, "round-part", for its commit. A
    rebase brings main's commits, up to base's: with Go code of a package the lane touches among them, no round ran the two together."""
    mine, why = seeded(files), ""
    rounds, whole = passes("round"), passes("round")
    for at, says in passes("round-part").items():
        rounds.setdefault(at, set()).update(says)
    onmain = git("merge-base", "origin/main", base or tip)
    for at in sorted(rounds, key=lambda c: c not in (tip, *was)):
        if at not in (tip, *was) and branch.replace("/", "-") + ".tsv" not in rounds[at] or run("git", "cat-file", "-e", f"{at}^{{commit}}")[0]:
            continue
        def came(onto):
            return files_of(l[2:] for l in must("cherry", at, onto, timeout=300).splitlines() if l[0] == "+")
        if at not in (tip, *was):
            # What differs, less what a rebase brought from under the lane.
            differs = seeded(must("diff", "--name-only", "--no-renames", at, tip).splitlines())
            if differs := differs - (came(git("merge-base", base or "origin/main", tip)) - mine):
                if at not in whole or (reach := reseeds(differs, path)) == "all":
                    continue
                if reach:
                    why = f"only test files differ from {at[:9]}, whose round holds but for the seeded tests of {reach}, which alone round.sh runs"
                    continue
        if both := sorted({os.path.dirname(f) or f for f in came(onmain) if is_go(f)} & {os.path.dirname(f) or f for f in mine}):
            why = f"main has new Go code in {' '.join(both)} since the round at {at[:9]}, which needs another on top of it"
            continue
        return ""
    return why or "no round.sh is recorded"


def kept_reason(lane, full):
    """kept_reason returns the reason ready took to go on unchecked at that commit."""
    kept = lane.get("ready", {})
    return kept.get("unchecked") if kept.get("commit") == full else None


def checked(name, tip, commits, unchecked, was=(), base=None):
    """checked stops for a lane that changes Go code, or holds another lane's commits, with no pregate.sh --full passed at tip or at one of
    was, the commits a rebase alone sets apart from it; for one that needs_round and has none that counts; and for one whose commits
    change models/ while a configuration they affect has no pass, at tip, that the gate would skip on. base is what the lane goes on, None while
    that is not known. Not with a reason to go on unchecked, which the lane's note keeps. A batch's lanes were asked each."""
    files = files_of(commits)
    no_report(name, files)
    lane = read()["lanes"][name]
    path = worktrees().get(lane["branch"])
    why, go = "", False
    if not lane.get("members"):
        if any(map(is_go, files)):
            why = "changes Go code"
        elif under := stacked(name, was[0] if was else tip, base or "origin/main"):
            why = f"holds the commits of {' and '.join(under)} too"
        go = unchecked or needs_round(tip, files, base or "origin/main", path or MAIN)
    if not why and not go and not gated_alone(files):
        return
    if unchecked:
        note = lane.get("note", "")
        if (why or seeded(files) or gated_alone(files)) and unchecked not in note:
            change(name, {"note": f"{note}{note and '; '}unchecked: {unchecked}"})
        return
    path = path or "its worktree"
    # Both in one message, as each takes most of an hour and they can run side by side.
    missing = []
    if why and not passes("full").keys() & {tip, *was}:
        open_ = left(path) if os.path.isdir(path) and git("rev-parse", "HEAD", cwd=path) == tip else None
        if open_ is None or open_:
            missing = [("pregate.sh --full", "no pregate.sh --full passed" + (f", {len(open_)} of its checks are open, which alone it runs: {', '.join(open_[:4])}"
                                                                             + ", ..." * (len(open_) > 4) if open_ else ""))]
    if go and (none := no_round(name, lane["branch"], tip, files, was, base, path if os.path.isdir(path) else MAIN)):
        missing.append(("round.sh", none))
    if missing:
        stop(f"{name} {why or 'changes what seeded tests read'}, and " + " and ".join(what for _, what in missing) + f" (at {tip[:9]})\nRun first:\n  "
             + "\n  ".join(f"cd {path} && {DEV}/{cmd}" for cmd, _ in missing) + "\nor go past it with --unchecked REASON")
    if not gated_alone(files):
        return
    try:
        none = modelpass.unchecked(MAIN, REPO, tip, files)
    except (modelpass.Unknown, OSError, ValueError, subprocess.TimeoutExpired) as e:
        stop(f"which models of {name} are checked cannot be told: {e}\nTry again later, or go past it with --unchecked REASON")
    cloud = [c for c in none if cloud_pass(c, tip)]
    if cloud:
        print(f"lane: {len(cloud)} configurations passed in a cloud session alone, so the gate runs them again")
    if none := [c for c in none if c not in cloud]:
        stop(f"{name} changes models/, and {len(none)} configurations it affects have no pass at {tip[:9]} that the gate would skip on, nor one of a cloud "
             "session:\n  " + "\n  ".join(none) + f"\nRun them first: cd {path} && {DEV}/pregate.sh --models {' '.join(none)}\nor go past it with --unchecked REASON")


def ship(name, reviewed, on, pushed=None, unchecked=None):
    l = read()["lanes"].get(name) or stop(f"no lane {name}: lane.py set {name} stage=review")
    members = l.get("members", {})
    need_hosts()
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
        if not passed_by(sha):
            check(tip, l["base"])
            print(f"lane: gate/{l['gate']} holds {tip[:9]} already, and nothing waits to land it")
            change(name, {"stage": "gate", "next": "lands by itself"})
            return lander(name)
        print(f"lane: main moved past gate/{l['gate']}, which cannot land any more")
    under, base = base_of(name, l, on)
    check(tip, base)
    no_merge(name, tip, base)
    was = full, tip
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
    reasons = [r for r in [unchecked or kept_reason(l, full)] + [kept_reason(read()["lanes"].get(n, {}), c) for n, c in members.items()] if r]
    checked(name, tip, must("rev-list", f"{base}..{tip}").split(), unchecked or kept_reason(l, full), was, base)
    res = [f"{HOME}/.claude/bin/res", "run", "--first", "--cpu", "4", "--mem", "4", "--minutes", "5", "--name", f"rock-solid {name}: lint", "--"]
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
    log(f"{name}: shipped {tip[:9]} as gate/{to} on {under} {base[:9]}, reviewed at {full[:9]}" + f", unchecked: {'; '.join(reasons)}" * bool(reasons))
    print(f"lane: pushed gate/{to} at {tip[:9]} on {under}:\n{git('log', '--format=%h %s', f'{base}..{tip}')}", flush=True)
    if pushed:
        pushed(to)
    lander(name)


# ---------------------------------------------------------------- batches

def gated_alone(files):
    """gated_alone returns the files that make a change a protocol lane's: its specs under models/."""
    return sorted(f for f in files if f.startswith("models/"))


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
        no_merge(n, tips[n], base)
        if below := [b for b in beneath(lanes, n, tips[n], base) if b not in reviewed]:
            stop(f"{n} holds commits of {' and '.join(below)}, not shipped yet, which its review did not read: batch them too, or rebase without them")
    commits = picks(tips, base)
    pkgs = {}
    for n, cs in commits.items():
        if not cs:
            stop(f"{under} holds all of {n} already")
        files = files_of(cs)
        no_report(n, files)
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


def build(name, reviewed, under, base, commits, on, pushed=None):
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
    ship(name, must("rev-parse", "HEAD", cwd=path), on, pushed)


def batch(name, specs, force, dry, on):
    reviewed = {}
    for s in specs:
        n, _, c = s.partition(":")
        reviewed[n] = commit_id(c)
    under, base, commits = plan(name, reviewed, force, on)
    for n, full in reviewed.items():
        l = read()["lanes"][n]
        checked(n, must("rev-parse", f"refs/heads/{l['branch']}"), commits[n], kept_reason(l, full), (full,), base)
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


def again(name, lanes):
    """again returns the name of a batch built anew: NAME-2, or the next number free."""
    stem = re.sub(r"-\d+$", "", name)
    return next(n for n in (f"{stem}-{i}" for i in range(2, 1000)) if n not in lanes and not git("rev-parse", "-q", "--verify", f"refs/heads/{n}"))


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
    failed = failed_runs(l["gate"], sha, runs)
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
    new = again(name, lanes)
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


# ---------------------------------------------------------------- the plan

FULL = 4  # lanes a batch holds
BOOKING = ("changes", "wait", "first", "plan", "gate", "lint")  # gate.yml's jobs that plan and book, and lint, minutes on the box's own runner that start at once


def ready(name, reviewed, unchecked=None):
    """ready marks a reviewed lane for plan, at the commit that was reviewed."""
    l = read()["lanes"].get(name) or stop(f"no lane {name}: lane.py set {name} stage=review")
    if l["stage"] not in WORKED:
        stop(f"{name} is {l['stage']}: a lane is ready before its gate")
    full = commit_id(reviewed)
    tip = git("rev-parse", "-q", "--verify", f"refs/heads/{l['branch']}") or stop(f"no branch {l['branch']}")
    fetch()
    if odd := same(full, tip, must("rev-parse", "origin/main")):
        stop(f"{l['branch']} at {tip[:9]} is not what was reviewed at {full[:9]}:\n{odd}\nHave the difference reviewed, then ready it at {tip[:9]}")
    no_merge(name, tip, "origin/main")
    lanes = read()["lanes"]
    under = [f"^{git('merge-base', tip, 'refs/heads/' + lanes[n]['branch'])}" for n in beneath(lanes, name, tip, "origin/main") if n in lanes]
    under += [f"^{on['at']}" for on in [stands(l)] if on]
    own = set(must("rev-list", tip, "^origin/main", *under).split())
    checked(name, tip, [c for c in picks({name: tip}, "origin/main")[name] if c in own], unchecked, (full,))
    change(name, {"ready": {"commit": full, "at": time.time()} | ({"unchecked": unchecked} if unchecked else {}), "next": "ready: lane.py plan"})


def started(name, sha, runs, since):
    """started says why gate/<name>, pushed at since, counts as started, or nothing: a run of posix, maelstrom or getting-started under way
    (they start at the push), a job of its gate run that checks something, no run yet a moment after the push, or no answer from GitHub."""
    mine = gate_runs(name, sha, runs)
    if not mine:
        return "was pushed under 2 minutes ago, before GitHub shows its runs" if time.time() - since < 120 else ""
    if other := sorted(w for w, r in mine.items() if w != "gate" and r["status"] in ("in_progress", "completed")):
        return f"has a {' and '.join(other)} run under way"
    if "gate" not in mine:
        return ""
    try:
        jobs = poll.read(ENV)["jobs"].get(str(mine["gate"]["id"]))
    except poll.Old as e:
        return f"has started a job as far as anyone knows: GitHub does not say ({e})"
    if jobs is None:
        return "has ended"
    return "has started a job" if any(j["name"].split(" (")[0] not in BOOKING and (j["status"] == "in_progress" or j.get("conclusion") not in (None, "skipped"))
                                      for j in jobs) else ""


def fresh(taken):
    """fresh returns a new batch's name, b<month><day><letters>, which no lane, branch or gate has."""
    stem, letters = "b" + time.strftime("%m%d"), "abcdefghijklmnopqrstuvwxyz"
    return next(n for n in (stem + c for c in [*letters, *(a + b for a in letters for b in letters)])
                if n not in taken and not git("rev-parse", "-q", "--verify", f"refs/heads/{n}")
                and not git("rev-parse", "-q", "--verify", f"refs/remotes/origin/gate/{n}"))


def plan_gates(go):
    """plan_gates decides the gates of the ready lanes, says why, and with go sends them: a protocol lane gates alone, the others join
    the queue's last gate while it is a batch that has started no job, with room and no package shared, else batches of their own
    after it, oldest ready first. What has started, and every gate but the last, is never changed: a batch rebuilt there would
    rebuild every gate stacked on it."""
    lanes = read()["lanes"]
    ready = sorted((n for n, l in lanes.items() if l.get("ready") and l["stage"] in WORKED), key=lambda n: lanes[n]["ready"]["at"])
    if not ready:
        return print("lane: no lane is ready: lane.py ready LANE COMMIT, once its review is done")
    fetch()
    under, base = base_of("", {}, None)
    runs = runs_file()
    tail = next((n for n, l in lanes.items() if l.get("members") and l["stage"] == "gate" and under == f"gate/{l.get('gate')}"), None)
    room, closed = 0, ""
    if under == "main":
        closed = "the queue is empty"
    elif not tail:
        closed = f"{under}, the queue's last gate, is no batch"
    elif len(lanes[tail]["members"]) >= FULL:
        closed = f"{tail}, the queue's last gate, is full"
    elif why := started(lanes[tail]["gate"], base, runs, lanes[tail]["since"]):
        closed = f"{tail}, the queue's last gate, {why}"
    else:
        room = FULL - len(lanes[tail]["members"])
    print(f"lane: the queue ends at {under} ({base[:9]})" + (f": {closed}" if closed else
          f", batch {tail} of {' '.join(lanes[tail]['members'])}, which has started no job"))

    waits, tips, below = {}, {}, {}
    for n in ready:
        l = lanes[n]
        tip = git("rev-parse", "-q", "--verify", f"refs/heads/{l['branch']}")
        if not tip:
            waits[n] = f"there is no branch {l['branch']}"
        elif odd := same(l["ready"]["commit"], tip, base):
            waits[n] = f"at {tip[:9]} it is not what was ready at {l['ready']['commit'][:9]}: once reviewed, lane.py ready {n} {tip[:9]}"
        else:
            under_it = list(beneath(lanes, n, tip, base))
            if notready := [b for b in under_it if b not in ready]:
                waits[n] = f"it holds commits of {' and '.join(notready)}, not ready"
            tips[n], below[n] = tip, [b for b in under_it if b in ready]
    while late := [n for n in tips if n not in waits and any(b in waits for b in below[n])]:
        for n in late:
            waits[n] = f"it is stacked on {' and '.join(b for b in below[n] if b in waits)}, which waits"
    tips = {n: t for n, t in tips.items() if n not in waits}
    commits = picks(tips, base) if tips else {}
    files = {n: files_of(cs) for n, cs in commits.items()}
    for n, cs in commits.items():
        if not cs:
            waits[n] = f"{under} holds all of it already"
    pkgs = {n: {p for p in map(package, fs) if p} for n, fs in files.items()}
    below = {n: [b for b in bs if b in commits and b not in waits] for n, bs in below.items()}

    gates = []  # in the order they queue: {"name", "lanes", "pkgs", "alone", "rebuilds"}
    if room:
        members = lanes[tail]["members"]
        gates.append({"name": again(tail, lanes), "lanes": [], "rebuilds": tail, "alone": False,
                      "pkgs": {p for f in files_of([c for cs in picks(members, lanes[tail]["base"]).values() for c in cs]) for p in [package(f)] if p}})
    where, why = {}, {}
    todo = [n for n in ready if n in commits and n not in waits]
    while todo:
        n = next(n for n in todo if all(b in where for b in below[n]))  # a stacked lane after the lanes under it
        todo.remove(n)
        floor = max((where[b] for b in below[n]), default=0)
        if alone := gated_alone(files[n]):
            gates.append({"name": n, "lanes": [n], "alone": True})
            where[n], why[n] = len(gates) - 1, f"gates alone: it changes {' '.join(alone[:4])}"
            continue
        no = [closed] if closed else []
        if below[n]:
            no.append(f"it goes after {' and '.join(below[n])}, under it")
        for i, g in enumerate(gates):
            size = len(g["lanes"]) + (len(lanes[g["rebuilds"]]["members"]) if g.get("rebuilds") else 0)
            label = g.get("rebuilds") or g["name"]
            if g["alone"]:
                continue
            if i < floor:
                no.append(f"{label} comes before {' and '.join(below[n])}")
            elif size >= FULL:
                no.append(f"{label} is full")
            elif shared := both(pkgs[n], g["pkgs"]):
                no.append(f"it shares {' '.join(sorted(shared)[:3])} with {label}")
            else:
                g["lanes"].append(n)
                g["pkgs"] |= pkgs[n]
                where[n] = i
                why[n] = (f"joins {label}, the queue's last gate, as {g['name']}: no job started, room, no package shared" if g.get("rebuilds")
                          else f"goes in batch {g['name']}" + (": " + "; ".join(no) if no else ""))
                break
        else:
            gates.append({"name": fresh(set(lanes) | {g["name"] for g in gates}), "lanes": [n], "pkgs": set(pkgs[n]), "alone": False})
            where[n], why[n] = len(gates) - 1, f"goes in new batch {gates[-1]['name']}" + (": " + "; ".join(no) if no else "")
    for n in ready:
        print(f"lane: {n} " + (why[n] if n in why else f"waits: {waits[n]}"))
    gates = [g for g in gates if g["lanes"]]
    on = under
    print("lane: the gates to send, in order:" if gates else "lane: no gate to send")
    for g in gates:
        old = lanes[g["rebuilds"]]["members"] if g.get("rebuilds") else {}
        if old:
            on = named(lanes[g["rebuilds"]]["base"])
        print(f"  {g['name']} on {on}: {' '.join([*old, *g['lanes']])}" + (f" (rebuilds {g['rebuilds']}, whose runs are cancelled)" if old else ""))
        on = g["name"]
    if not go:
        return
    on = under
    for g in gates:
        reviewed = {n: lanes[n]["ready"]["commit"] for n in g["lanes"]}
        if g["alone"]:
            ship(g["name"], reviewed[g["name"]], on)
        elif g.get("rebuilds"):
            rebuild(g["rebuilds"], g["name"], reviewed, base)
        else:
            build(g["name"], reviewed, *plan(g["name"], reviewed, False, on), on)
        on = "gate/" + read()["lanes"][g["name"]]["gate"]


def named(base):
    """named returns what --on calls a gate's base: main, or the gate at it."""
    if ancestor(base, "origin/main"):
        return "main"
    gate = git("for-each-ref", "--format=%(refname:lstrip=4)", "--points-at", base, "refs/remotes/origin/gate/").split("\n")[0]
    return f"gate/{gate}" if gate else stop(f"no gate is at {base[:9]}, which a gate in flight is on")


def rebuild(old, new, joining, sha):
    """rebuild builds the batch old, the queue's last gate, anew as new with the lanes joining it, on old's base. Only once new's gate is
    pushed are old's runs cancelled, its lander stopped and the batch stopped: a rebuild that stops before leaves old as it was, and
    new gone."""
    l = read()["lanes"][old]
    on = named(l["base"])
    reviewed = l["members"] | joining

    def retire(to):
        for pid in landers(l["gate"], processes()):
            with contextlib.suppress(OSError):
                os.kill(pid, signal.SIGTERM)
        left = []
        for r in gate_runs(l["gate"], sha, runs_file()).values():
            if r["status"] != "completed":
                rc, out = run("env", "CANCEL_BY=lane", f"{DEV}/cancel.sh", str(r["id"]), f"lane.py plan rebuilds {old} as {new} with {' '.join(joining)}",
                              timeout=600)
                if rc:
                    left.append(f"{r['id']} ({out[:100]})")
        change(old, {"stage": "stopped", "next": "", "note": f"lanes: {' '.join(l['members'])}; rebuilt as {new} with {' '.join(joining)}"})
        if left:
            print(f"lane: CANCEL BY HAND, or gate/{l['gate']} may land beside gate/{to}: scripts/dev/cancel.sh for run {' and '.join(left)}")
    planned = plan(new, reviewed, False, on, l["gate"])
    try:
        build(new, reviewed, *planned, on, retire)
    except SystemExit:
        if read()["lanes"].get(new, {}).get("stage") != "gate":
            run("git", "worktree", "remove", "--force", f"{MAIN}/.claude/worktrees/{new}")
            run("git", "branch", "-D", new)
            with table() as t:
                t["lanes"].pop(new, None)
            print(f"lane: the rebuild stopped before its push: {old} goes on as it was, and {new} is gone")
        raise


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
            hosts = [m.ssh[-1] for m in MACHINES.values() if m.ssh]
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
        return run(*MACHINES["box"].ssh, "~/runs/res ls | head -1; cat ~/.cache/claude-res/ledger.json")[1].partition("\n")[::2]
    for where, look in [("the Mac's ledger", mac)] + ([("the box's ledger", box)] if "box" in MACHINES and MACHINES["box"].ssh else []):
        head = stuck_head(where, *look())
        if head:
            run("sleep", "45")  # a waiter asks again within 40 s of room
            again = stuck_head(where, *look())
            if again and again["pid"] == head["pid"]:
                yield where, f"'{head['name'][:60]}' has waited {ago(head['since'])} for {head['cpu']:g} cpu {head['mem']:g} GB, which are free: res ls"
    for lines in waiting_boxruns():
        refused = {}
        for l in lines:
            m = re.match(r"boxrun: (\S+) has no room for (\S+) cpu (\S+) GB: .* free (\S+) cpu (\S+) GB", l)
            if m:
                need, has = (float(m[2]), float(m[3])), (float(m[4]), float(m[5]) - .5)
                refused.setdefault(m[1], []).append(need[0] <= has[0] and need[1] <= has[1] and "held alone" not in l)
        for runner, fits in refused.items():
            # Runs on the Mac and in its VM wait in the Mac's one line, whose head is looked at above; behind it, room for one is not a fault.
            if runner not in ("local", "rs-ci") and len(fits) > 2 and all(fits[-2:]):  # it says so once every 5 minutes
                yield f"boxrun on {runner}", f"'{lines[0][8:68].strip()}' is refused for over 10 min though it fits: res ls there"


def waiting_boxruns():
    """waiting_boxruns yields what each boxrun that has not started said, line by line."""
    for path in glob.glob(f"{STATE}/runs/failed/.run.*"):
        with contextlib.suppress(OSError):  # the run ended
            if time.time() - os.path.getmtime(path) > 720:
                continue
            with open(path, errors="replace") as f:
                lines = [l for l in f if l.startswith("boxrun: ")]
            if lines and not any(re.search(r", waited \d+ s|dispatched to", l) for l in lines):
                yield lines


def away(lanes, procs):
    """A runner that waiting work names is gone: one a boxrun was refused by and now cannot reach, the VM rs-test stopped, or a class of
    GitHub's self-hosted runners with a job queued 10 minutes and none online (but a lent machine's, away at times)."""
    waits = {}
    for lines in waiting_boxruns():
        had = set()
        for m in filter(None, (re.match(r"boxrun: (\S+) (has no room|unreachable|could not be reached)", l) for l in lines)):
            had |= {m[1]} if m[2] == "has no room" else set()
            if m[1] in had:
                waits.setdefault(m[1], {})[id(lines)] = m[2] != "has no room"
    for runner, gone in waits.items():
        if all(gone.values()) or runner == "rs-test" and run("limactl", "list", "--format", "{{.Status}}", "rs-test")[1].strip() == "Stopped":
            yield runner, f"{len(gone)} waiting boxruns name it and it is gone" + (": rs-test.sh up" if runner == "rs-test" else "")
    with contextlib.suppress(poll.Old):  # requests tells that
        snap = poll.read(ENV)
        since = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(time.time() - 600))
        for c in (c for m in MACHINES.values() if m.reach != "lent" for c in m.runners):
            n = sum(j["status"] == "queued" and c in j["labels"] and j["created_at"] < since for js in snap["jobs"].values() for j in js)
            if n and not any(r["status"] == "online" and c in [l["name"] for l in r["labels"]] for r in snap["runners"]):
                yield c, f"{n} GitHub jobs wait over 10 min for it and no such runner is online"


def reported(lanes, procs):
    """A cloud branch holds a final report that nobody took in, by cloudwait.sh or fetch, or by hand with its commits."""
    import lanecloud
    left = lanecloud.untaken()
    if left and not os.path.exists(lanecloud.TAKEN):
        raise OSError(f"{len(left)} reports, and no record of what was taken in: run scripts/dev/cloudwait.sh")
    for branch in left:
        if not lanecloud.held(branch, lanes):
            pushed_at = int(git("log", "-1", "--format=%ct", f"refs/remotes/origin/{branch}", "--"))
            yield branch, f"reported, not taken in, pushed {ago(pushed_at)} ago: scripts/dev/cloudwait.sh takes it in, and has to run"


def quiet(lanes, procs):
    """A lane somebody works on, and each stack it rides in, shows no sign of life for an hour, or for 4 when a cloud session does, of which only its
    pushes are seen; a stack at the gate is for `gates`. The hour starts no earlier than the stage was set, or this machine. A session that
    reported since it was put on the lane has ended: `reported` tells of that, and here is nobody to ask until fetch made the lane."""
    import lanecloud
    trees, ended = worktrees(), lanecloud.final(lanecloud.blobs(sorted({l["cloud"] for l in lanes.values() if l["stage"] in WORKED and l.get("cloud")})))
    for n, l in lanes.items():
        if l["stage"] in WORKED:
            said = ended.get(l.get("cloud"))
            if not l.get("fetched") if l.get("reported") else said and said != l.get("before"):
                continue
            def seen(n):
                o = lanes[n]
                at = max(life(o, trees.get(o["branch"], ""), procs, lane_trees(lanes, trees), session_trees(n, lanes)), o["since"])
                return at if in_cloud(o) else max(at, time.time() - procs.get(1, (0, 1e10))[1])

            def still(n):
                return time.time() - seen(n) > HOUR * (4 if in_cloud(lanes[n]) else 1)
            # A stack is told of itself, once: of lanes on the same commits the one named as its branch is it, else the first.
            first = lambda x: (lanes[x]["branch"] != x, x)
            if still(n) and all(lanes[s]["stage"] != "gate" and first(n) < first(s) and n in ridden(s, lanes) and still(s) for s in ridden(n, lanes)):
                yield n, f"{l['stage']}, {l['cloud']} has not moved for {ago(seen(n))}: read its cloud session, or set its stage" if in_cloud(l) \
                    else f"{l['stage']}, no sign of life for {ago(seen(n))}: ask its agent, or set its stage"


# Hours after it was sent that a gate may still run, or wait to land once it passed; in any other state half an hour. A gate on one that
# has not landed has 3 more.
PATIENCE = {"running": 3, "passed": 2}


def last_word(name):
    """last_word returns the last line of the log of gate/<name>'s lander, or ''."""
    with contextlib.suppress(OSError), open(f"{STATE}/runs/land-{name}.log") as f:
        return (f.read().strip().splitlines() or [""])[-1]
    return ""


def gates(lanes, procs, keep=True):
    """A lane's gate failed (and why), nothing waits to land it, or it has not landed for hours though its lander lives, which asks again for ever."""
    rc, out = run("git", "fetch", "-q", "origin", "main", CLOUD)
    if rc:
        raise OSError(f"git fetch: {out}")
    runs = runs_file()
    for n, l in lanes.items():
        if l["stage"] != "gate":
            continue
        if not l.get("gate"):
            yield n, f"at the gate, but the table names none: ship it, or lane.py set {n} gate=NAME"
            continue
        sha, state = gate(l["gate"], runs)
        waits = 3 if l.get("base") and not on_main(l["base"]) else 0
        if state.startswith("FAILED"):
            of = next((b for b, x in lanes.items() if x.get("members") and (b == n or n in x["members"]) and x.get("gate") == l["gate"]), "")
            why = gatecause.causes(ENV, failed_runs(l["gate"], sha, runs), keep)
            yield n, f"gate/{l['gate']} {state}: {why}: " + (f"lane.py batch-drop {of} <the lane whose package failed>" if of else "fix it and ship again")
        elif state == "landed":
            continue
        elif landers(l["gate"], procs):
            if last_word(l["gate"]).endswith(" is not clean"):
                yield n, f"gate/{l['gate']} waits to land: {last_word(l['gate'])}: commit or take out what is there, and its lander goes on within 5 minutes"
            elif runs is not None and time.time() - l["since"] > HOUR * (PATIENCE.get(state.split()[0], .5) + waits):
                yield n, f"gate/{l['gate']} is {state}, not landed {ago(l['since'])} after it was sent: runs/land-{l['gate']}.log, and its runs on GitHub"
        elif state == "not pushed":
            yield n, f"gate/{l['gate']} never reached origin: ship it again"
        else:
            said = last_word(l["gate"])
            yield n, f"gate/{l['gate']} is {state} and has no lander{said and f', whose last word was: {said}'}: lane.py lander {n}"


def requests(lanes, procs):
    """Under 1,000 of the hour's GitHub requests are left, or the one pass that asks GitHub for every script has not written for 3 minutes."""
    try:
        snap = poll.read(ENV)
    except poll.Old as e:
        yield "poller", f"{e}: every wait stands still"
        return
    if snap["left"] < 1000:
        yield "GitHub", f"{snap['left']} requests left until {time.strftime('%H:%M', time.localtime(snap['reset']))}: see what asks so often"


def jobs(lanes, procs):
    """A launchd job is not loaded, or made no pass for too long (loops.sh says which and when). Its own is for loops.sh status and the table."""
    out = run(f"{DEV}/loops.sh", "status", "fleet preempt health rs-ci rs-ci-res")[1]
    lines = [l.partition(": ") for l in out.splitlines()]
    if len(lines) != 5:
        raise OSError(f"loops.sh: {out[:200]}")
    yield from ((n, text) for n, _, text in lines if not text.startswith("ok"))


def watch(dry):
    from next import cases
    lanes, procs, found, unread = read()["lanes"], processes(), {}, {}
    for case in hung, ledger, away, gates, reported, quiet, requests, jobs, *opscheck.cases(ENV, dry), *cases(dry):
        try:
            for who, text in case(lanes, procs, *[False] * (dry and case is gates)):
                found[f"{case.__name__}\t{who}"] = text
        except Exception as e:  # a case that cannot look must not keep the others from looking, nor pass for a quiet one
            unread[case.__name__] = f"{type(e).__name__}: {e}"[:200].replace("\n", " ")
    now = time.time()
    with table() if not dry else contextlib.nullcontext(read()) as t:
        w = t.setdefault("watch", {"open": {}, "unread": {}})
        w["unread"] = {c: [w["unread"].get(c, [now])[0], why] for c, why in unread.items()}
        found |= {f"unread\t{c}": f"could not look since {ago(at)} ago: {why}" for c, (at, why) in w["unread"].items() if now - at > HOUR / 4}
        lines = []
        for key, text in found.items():
            f = w["open"].setdefault(key, {"since": now, "told": 0})
            if now - f["told"] > (1 if key.startswith("room\t") else 24) * HOUR:
                lines.append((key, text if f["since"] == now else f"still, since {ago(f['since'])}: {text}"))
                f["told"] = now
            f["text"] = text
        for key in [k for k in w["open"] if k not in found and k.split("\t")[0] not in unread]:
            lines.append((key, f"cleared after {ago(w['open'].pop(key)['since'])}"))
        w["at"] = now
        unheard = [f for f in w["open"].values() if now - f["since"] >= HOUR / 2 and not f.get("shown")]
        if unheard and not dry and not opscheck.listening(STATE):
            opscheck.show([f["text"] for f in unheard])
            for f in unheard:
                f["shown"] = now
        for n, l in t["lanes"].items():
            if not dry and "gates" not in unread and l["stage"] == "gate" and l.get("gate") and gate(l["gate"], None)[1] == "landed":
                l.update(stage="landed", since=now)
                l.pop("next", None)
                log(f"{n}: gate/{l['gate']} landed")
        if not dry:
            with open(FINDINGS, "a") as f:
                f.writelines(f"{time.strftime('%Y-%m-%dT%H:%M:%S%z')}\t{k}\t{' '.join(x.split())}\n" for k, x in lines)
    show_findings({"watch": w})


def silence():
    """silence says that the watchdog has made no pass for half an hour, or ''."""
    at = read().get("watch", {}).get("at", 0)
    return f"WATCHDOG: SILENT, last pass {ago(at)} ago: scripts/dev/loops.sh status" if time.time() - at > HOUR / 2 else ""


def listen():
    t = read()
    show_findings(t)
    sys.stdout.flush()
    opscheck.listen(STATE, bool(t.get("watch", {}).get("open")), silence)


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

def sign(l, seen):
    """sign returns a lane's last sign of life as the table shows it."""
    return (ago(seen) if seen else "-") if not in_cloud(l) else f"push {ago(seen)}" if seen else "no push"


def stacks(lanes, runs):
    """stacks returns a line for each lane that stands on commits its lower lane no longer has, or on a gate that failed."""
    for n, l in lanes.items():
        on = stands(l)
        if not on or on_main(on["at"]):
            continue
        name, low = on["name"], lanes.get(on["name"])
        if name.startswith("gate/"):
            if (state := gate(name[5:], runs)[1]).startswith("FAILED"):
                yield f"{n} stands on {name}, {state}: lane.py restack {n} <the gate made anew, or main>"
        elif low and not ancestor(on["at"], f"refs/heads/{low['branch']}"):
            yield f"{n} stands on {name} as it was at {on['at'][:9]}, rebased or changed since: lane.py restack {n}"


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
        rows.append((n, l["stage"] + " by hand" * bool(l.get("by_hand")), ago(l["since"]), sign(l, life(l, path, procs, others, session_trees(n, t["lanes"]))) if l["stage"] in WORKED else "-",
                     git("rev-parse", "--short=9", l["branch"], "--").split("\n")[0] or "none", state, l["branch"],
                     os.path.basename(path) or "none", l.get("next") or "-", l.get("note") or "-"))
    widths = [max(len(r[i]) for r in rows) for i in range(len(rows[0]) - 1)] + [0]
    for r in rows:
        print("  ".join(c.ljust(w) for c, w in zip(r, widths)).rstrip())
    for line in overlaps(live, everything):
        print("OVERLAP: " + line)
    for line in stacks(live, runs):
        print("STACK: " + line)
    if runs is None:
        print("GATE: no answer from GitHub for over 3 minutes, so a gate's state may be old")
    show_findings(t)


def change(name, pairs):
    """change sets a lane's values and logs them."""
    with table() as t:
        l = t["lanes"].setdefault(name, {"branch": name, "stage": "building", "since": time.time()})
        for k, v in pairs.items():
            if k == "stage" and l["stage"] != v:
                l["since"] = time.time()
                l.pop("by_hand", None)
                l.pop("ready", None)  # of the stage before
            if k == "gate":
                l.pop("base", None)  # of the gate before, which ship chose
            if k == "cloud":
                l.pop("reported", None)  # set again for a new session, too
                l["before"] = git("rev-parse", "-q", "--verify", f"refs/remotes/origin/{v}:{REPORT}")  # not that session's
            l[k] = v
            if not v:
                l.pop(k)
        l.setdefault("branch", name)
        log(f"{name}: " + " ".join(f"{k}={v}" for k, v in pairs.items()))


def set_(name, args):
    by_hand = "--by-hand" in args
    args = [a for a in args if a != "--by-hand"]
    pairs = dict(a.split("=", 1) for a in args if "=" in a)
    if not re.fullmatch(r"[A-Za-z0-9._-]+", name) or len(pairs) != len(args) or set(pairs) - {"stage", "next", "note", "gate", "branch", "cloud"} \
            or not re.match("cloud/.|$", pairs.get("cloud", "")) \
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
    elif a[0] == "ship" and len(a) in (4, 6, 8) and a[2] == "--reviewed" and set(a[4::2]) <= {"--on", "--unchecked"} and len(set(a[4::2])) == len(a[4::2]):
        more = dict(zip(a[4::2], a[5::2]))
        ship(a[1], a[3], more.get("--on"), unchecked=more.get("--unchecked"))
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
    elif a[0] == "ready" and (len(a) == 3 or len(a) == 5 and a[3] == "--unchecked" and a[4]):
        ready(a[1], a[2], (a[4:] or [None])[0])
    elif a in (["plan"], ["plan", "--go"]):
        plan_gates(len(a) == 2)
    elif a[0] == "lander" and len(a) == 2:
        lander(a[1])
    elif a[0] in ("fetch", "reports", "publish", "restack"):
        import lanecloud
        lanecloud.main(a)
    elif a in (["watch"], ["watch", "--dry"]):
        watch(len(a) == 2)
    elif a == ["listen"]:
        listen()
    else:
        sys.exit(__doc__)


if __name__ == "__main__":
    try:
        main(sys.argv[1:])
    finally:
        # session.sh names a lane's own session in WT_GUARD_OWNER; the coordinator has none.
        if sys.argv[1:2] not in (["watch"], ["listen"], ["reports"]) and not ENV.get("cloud") and not os.environ.get("WT_GUARD_OWNER") and not opscheck.listening(STATE):
            sys.stdout.flush()
            print("nobody listens to the watchdog: run lane.py listen in the background")
