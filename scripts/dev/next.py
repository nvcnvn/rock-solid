#!/usr/bin/env python3
"""next.py: what to start next, and what else is owed. It starts nothing; the coordinator decides.
  next.py                       room at GitHub and until when; what is owed, most urgent first, with its cost, its command and why it has to wait; what was put off
  next.py later WHEN [JOBSxMIN] TEXT...
                                puts something off: WHEN is idle, YYYY-MM-DD or YYYY-MM-DDTHH:MM, JOBSxMIN its hosted jobs and minutes, if known
  next.py done N                closes number N of those
The watchdog (lane.py watch) runs two cases of it, so lane.py listen hears them:
  room      under half of GitHub's hosted jobs in use and none queued for 10 minutes, while something owed fits: again after an hour, or once
            something else fits
  putoff    the date of something put off has come: again after a day, until it is closed
Everything is read: GitHub's runs from poll.py's file, the table and its log, the sessions' files and briefs, the passes and logs of round.sh and
pregate.sh. How long a gate, a round or a pregate.sh takes is how long the last 15 took: what is left of one is the median of those that took longer
than it has run already, less that time, and unknown when fewer than 3 did. A lane is reviewed when its note, or that of a review of it, says LAND and
not DO NOT LAND; a review is of a lane when the lane's line names it, or the review's name or brief names the lane.
Put off: putoff.tsv of the state folder. What was told: runs/next.json there."""
import contextlib, glob, json, math, os, re, statistics, subprocess, sys, time

import lane, poll
from lane import ENV, STATE, WORKED, ago, git, run
from machines import refuse_on_cloud

RUNS, PUTOFF, MEMORY = f"{STATE}/runs", f"{STATE}/putoff.tsv", f"{STATE}/runs/next.json"
LAST, HOUR = 15, 3600
HALF = poll.HOSTED_JOBS // 2
GATE_JOBS = 21  # hosted jobs of a gate, as ci-supply.py counts it
STACK = re.compile(r"(batch|stack)-?\w|b\d{4}[a-z]")


# ---------------------------------------------------------------- how long things take

def stamp(folder):
    """stamp returns when round.sh or pregate.sh made a log folder, .../MMDD-HHMMSS-xxxxxx."""
    t = time.strptime(f"{time.localtime().tm_year}{os.path.basename(folder)[:11]}", "%Y%m%d-%H%M%S")
    return time.mktime(t) if time.mktime(t) < time.time() + 86400 else time.mktime((t[0] - 1, *t[1:8], -1))


def history():
    """history returns {kind: [(began, minutes, hosted jobs), ...]}, oldest first, of the gates that passed and the rounds and pregates that ran to their end."""
    out = {"gate": [], "round": [], "pregate": [], "pregate --full": []}
    with contextlib.suppress(OSError, subprocess.TimeoutExpired, ValueError):  # what flow.py filled last evening
        p = subprocess.run(["duckdb", "-readonly", "-json", f"{RUNS}/flow.duckdb",
                            "SELECT epoch(began) AS b, epoch(ended) AS e FROM gate WHERE conclusion = 'success' ORDER BY began"], capture_output=True, text=True, timeout=20)
        out["gate"] = [(g["b"], (g["e"] - g["b"]) / 60, GATE_JOBS) for g in json.loads(p.stdout or "[]")]
    for d in glob.glob(f"{RUNS}/round/*/*"):
        outs, ends = glob.glob(f"{d}/group-*.out"), glob.glob(f"{d}/group-*.rc")
        if outs and len(outs) == len(ends):
            jobs = 0
            for o in outs:
                with open(o, errors="replace") as f:
                    jobs += int((re.findall(r"^tryrun: run \d+ on .* in (\d+) jobs? on hosted", f.read(), re.M) or [0])[-1])
            out["round"].append((stamp(d), (max(map(os.path.getmtime, ends)) - stamp(d)) / 60, jobs))
    hosted = {}
    with contextlib.suppress(OSError), open(f"{RUNS}/boxrun-results.tsv", errors="replace") as f:
        for c in (l.split("\t") for l in f):
            if len(c) > 2 and c[2] == "hosted":
                hosted[c[1][:9]] = hosted.get(c[1][:9], 0) + 1
    with contextlib.suppress(OSError), open(f"{RUNS}/pregate/wall.tsv") as f:
        for c in (l.split("\t") for l in f):
            if len(c) > 4 and c[3] in ("", "full"):
                out["pregate --full" if c[3] else "pregate"].append((time.mktime(time.strptime(c[0], "%Y-%m-%dT%H:%M:%S")) - 60 * float(c[4]), float(c[4]), hosted.get(c[2], 0)))
    return {k: sorted(v) for k, v in out.items()}


def left(past, elapsed=0):
    """left returns the median of the minutes left of a run that has taken elapsed, by the last ones; None for too few."""
    longer = [m for _, m, _ in past[-LAST:] if m > elapsed]
    return statistics.median(longer) - elapsed if len(longer) >= 3 else None


def cost(kind, past):
    """cost returns the hosted jobs and minutes of one more, None for what the history cannot say."""
    minutes = left(past[kind])
    return statistics.median_high([j for *_, j in past[kind][-LAST:]]) if minutes else None, minutes


# ---------------------------------------------------------------- what runs

def under_way(snap, procs, past):
    """under_way returns {(what, kind): (minutes since it began, hosted jobs still to come)} of the gates, rounds and pregates that run."""
    out, now = {}, time.time()
    for m in filter(None, (re.search(ENV["shipping"] + r"([\w.-]*)", c) for *_, c in procs.values())):
        out[m.groups()[-1] or m.groups()[-3], "gate"] = 0, GATE_JOBS
    for r in snap["runs"]:
        if r["path"].endswith("/gate.yml") and r["status"] != "completed" and (r["head_branch"] or "").startswith("gate/"):
            # Its second stage's jobs show once its first is done.
            began = time.mktime(time.strptime(r["run_started_at"], "%Y-%m-%dT%H:%M:%SZ")) - time.timezone
            out[r["head_branch"][5:], "gate"] = (now - began) / 60, max(0, GATE_JOBS - len(snap["jobs"].get(str(r["id"]), [])))
    # Their processes hold the logs open, and a round that was killed leaves its folder as one at work does.
    logs = [p for p in glob.glob(f"{RUNS}/round/*/*/*") + glob.glob(f"{RUNS}/pregate/*-logs/*/*.log") if now - os.path.getmtime(os.path.dirname(p)) < 6 * HOUR]
    pid = ""
    for l in run("lsof", "-Fpn", "--", *logs)[1].splitlines() if logs else []:
        if l[:1] == "p":
            pid = int(l[1:])
        elif l[:1] == "n" and l[1:].startswith(RUNS):
            folder = os.path.dirname(l[1:])
            began, who = (now - stamp(folder)) / 60, os.path.basename(os.path.dirname(folder))
            if "/round/" in folder:
                groups = [open(o, errors="replace").read() for o in glob.glob(f"{folder}/group-*.out") if not os.path.exists(o[:-4] + ".rc")]
                out[who, "round"] = began, sum(3 for g in groups if "\ntryrun: run " not in "\n" + g)
            else:
                full, p = False, pid
                while p in procs and p > 1:
                    full, p = full or re.search(r"pregate\.sh .*--full", procs[p][2]), procs[p][0]
                out[who.removesuffix("-logs"), "pregate --full" if full else "pregate"] = \
                    began, full and began < 5 and cost("pregate --full", past)[0] or 0  # it asks for its jobs in its first minutes
    return out


# ---------------------------------------------------------------- what is owed

def sessions(procs):
    """sessions returns {lane: when its session ended, 0 while it runs} of the lane sessions of 3 days. One that was killed wrote no end: its last words are it."""
    out = {}
    for p in glob.glob(f"{RUNS}/sessions/*.env"):
        with contextlib.suppress(OSError, KeyError, IndexError, ValueError), open(p) as f:  # session.sh is writing it
            d = dict(l.rstrip("\n").split("=", 1) for l in f if "=" in l)
            if time.time() - os.path.getmtime(p) < 3 * 86400:
                out[d["lane"]] = 0 if any(d["session"] in c for *_, c in procs.values()) else \
                    time.mktime(time.strptime(d["ended"].split()[0], "%Y-%m-%dT%H:%M:%S")) if "ended" in d else os.path.getmtime(d["transcript"])
    return out


def last_lines():
    """last_lines returns {lane: (when, what)} of each lane's last line in the table's log."""
    out = {}
    with contextlib.suppress(OSError), open(lane.LOG, errors="replace") as f:
        for m in filter(None, (re.match(r"(\S+) ([\w.-]+): (.*)", l) for l in f)):
            out[m[2]] = m[1], m[3]
    return {n: (time.mktime(time.strptime(t[:19], "%Y-%m-%dT%H:%M:%S")), what) for n, (t, what) in out.items()}


def reviews(n, lanes):
    """reviews returns the review lanes of lane n since it was last put to review."""
    l, out = lanes[n], []
    said = f"{l.get('note', '')} {l.get('next', '')}"
    for r, x in lanes.items():
        if r.startswith("review-") and (x["stage"] in WORKED or x["since"] >= l["since"] - 60):
            brief = ""
            with contextlib.suppress(OSError), open(f"{STATE}/brief-{r}.md", errors="replace") as f:
                brief = f.read(1500)  # its subject, not each lane it speaks of
            if n in r or r in said or re.search(rf"\b{re.escape(n)}\b", brief):
                out.append(r)
    return out


def lands(n, lanes, seen):
    """lands says whether the last verdict of lane n's note, or without one of its reviews' notes, is LAND. "a DO NOT LAND, b LAND" is one for each."""
    for x in lanes[n], *sorted((lanes[r] for r in seen), key=lambda x: -x["since"]):
        said = re.findall(r"[^.,;:]*\bLAND\b", x.get("note") or "")
        if said := [c for c in said if re.search(rf"(?<![\w-]){re.escape(n)}(?![\w-])", c)] or said:
            return not re.search(r"(?i)\b(not?|never)\b|n't\b", said[-1])
    return False


def loose(lanes):
    """loose returns whether a cloud branch has commits that neither main nor a lane's branch here has, by their subjects: a conflict changes the patch."""
    trees = {l["branch"] for l in lanes.values() if l["stage"] not in lane.ENDED} & lane.worktrees().keys()
    here = set(git("log", "--since=14.days", "--format=%s", "origin/main", *(f"refs/heads/{b}" for b in trees)).splitlines())
    return lambda branch: bool(set(git("log", "--no-merges", "--format=%s", f"refs/remotes/origin/{branch}", "--not", "origin/main", "--remotes=origin/cloud/base-*",
                                       "--", ".", ":!CLOUD-REPORT.md").splitlines()) - here)


def items(lanes, sets, past, procs):
    """items returns what is owed, most urgent first, as (key, text, hosted jobs or None, minutes or None, command), and the stacks whose gate waits
    only for a run under way, {lane: its kinds}."""
    ended, log, trees, free = sessions(procs), last_lines(), lane.worktrees(), loose(lanes)
    gates, sat, came, unread, unstacked, checks, soon = [], [], [], [], [], [], {}
    new = [(branch, branch, 0, None, "reported and not taken in: scripts/dev/cloudwait.sh") for branch, _ in lane.reported(lanes, {})]
    stacks = {}
    for n, l in lanes.items():
        if l["stage"] not in WORKED:
            continue
        at, what = log.get(n, (0, ""))
        if ended.get(n, 0) > at:
            sat.append((n, f"{n} ({ago(ended[n])} ago)", 0, None, "session ended or was killed, the table not told: read runs/sessions/NAME.out, then lane.py set NAME"))
            continue
        if "reported=True" in what:
            came.append((n, f"{l.get('cloud', n).removeprefix('cloud/')} ({ago(at)} ago)", 0, None, "report came, nothing done since: read cloud-NAME.md, then lane.py set NAME"))
            continue
        stack, seen, note = STACK.match(n), reviews(n, lanes), l.get("note") or l.get("next") or ""
        reading, land = any(lanes[r]["stage"] in WORKED for r in seen), l.get("ready") or lands(n, lanes, seen)
        if l["stage"] == "review" and not (n.startswith("review-") or stack or land or reading):
            unread.append((n, f"{n} ({ago(l['since'])}{note and ': ' + note[:50]})", 0, None,
                           'in review, no review of it at work and no LAND in the table: start review-NAME, or lane.py set NAME note="LAND ..."'))
        done = stack or l["stage"] == "review" and land and not reading
        if done and l["branch"] not in trees and (l["branch"] == n or l["branch"] not in lanes) and free(l["branch"]):
            unstacked.append((n, n, 0, None, "reviewed, in no stack: into the next one, and lane.py set NAME branch=STACK"))
        # One that rides on another lane's branch is that lane's business, and one whose session runs, or that is being pushed, is its own.
        if done and (n, "gate") not in sets and l["branch"] in trees and ended.get(n) != 0 and (l["branch"] == n or l["branch"] not in lanes) and l["stage"] != "fixing":
            tip = git("rev-parse", "-q", "--verify", f"refs/heads/{l['branch']}")
            if tip and time.time() - int(git("log", "-1", "--format=%ct", tip)) > 600 and not lane.on_main(tip):
                stacks[n] = tip
    size = {n: int(git("rev-list", "--count", f"origin/main..{t}") or 0) for n, t in stacks.items()}
    full, state = lane.passes("full"), {}
    for n in sorted(stacks, key=size.get):
        tip, branch = stacks[n], lanes[n]["branch"]
        mine, rounds = branch.replace("/", "-"), []
        runs = {k for w, k in sets if w == mine}
        with contextlib.suppress(OSError), open(f"{RUNS}/pregate/{mine}.tsv") as f:
            rounds = [c for c in (l.split("\t") for l in f) if c[0].startswith("round")]
        files = lane.files_of(git("rev-list", "--no-merges", tip, "^origin/main").split())
        need = lane.needs_round(tip, files, "origin/main", trees[branch]) and lane.no_round(n, branch, tip, files, (), None)
        broke = need and "round" not in runs and rounds and rounds[-1][0] == "round-owes" and rounds[-1][1] == tip
        state[n] = {"tip": tip, "round": not need or "round" in runs, "full": not any(map(lane.is_go, files)) or tip in full or "pregate --full" in runs,
                    "runs": runs, "broke": broke, "why": need}
    for n, s in state.items():
        branch = lanes[n]["branch"]
        cd = f"cd {trees[branch]} && scripts/dev/"
        if s["broke"]:
            checks.append((f"{n} fix", f"{n}: its round at {s['tip'][:9]} found failures of its own", 0, None,
                           f"fix them: grep round-owes runs/pregate/{branch.replace('/', '-')}.tsv"))
        # The gate of a stack's top lands what is under it, by the top's checks. One that has passed the other check was to gate by itself.
        over = [m for m, o in state.items() if m != n and size[m] > size[n] and lane.ancestor(s["tip"], o["tip"])]
        if over and not (s["round"] or s["full"]) or any(state[m]["round"] and state[m]["full"] for m in over):
            continue
        if s["round"] and s["full"]:
            if s["runs"]:
                soon[n] = s["runs"]
            else:
                how = "lane.py plan --go" if lanes[n].get("ready") else f"lane.py ship {n} --reviewed {s['tip'][:9]}, if its review is done"
                gates.append((f"{n} gate", f"{n}: its checks are done, its gate is owed", *cost("gate", past), how))
            continue
        if not s["round"] and not s["broke"]:
            checks.append((f"{n} round", f"{n}: a round ({s['why'][:70]})", *cost("round", past), cd + "round.sh"))
        if not s["full"]:
            checks.append((f"{n} pregate", f"{n}: pregate --full, of which it runs what no pass covers", *cost("pregate --full", past), cd + "pregate.sh --full"))
    now = time.time()
    later = [(at, (f"putoff {n}", f"{text} (put off, number {n})", j, m, f"next.py done {n} once it is")) for n, _, at, j, m, text in put_off()]
    return gates + new + sat + came + unread + unstacked + [i for at, i in later if at and at <= now] + checks + [i for at, i in later if at is None], soon


def put_off():
    """put_off returns the open ones of the things put off, as (number, when it was, its time or None for idle, hosted jobs, minutes, text). A number is
    that of the line; a later line closes one."""
    rows, out = [], []
    with contextlib.suppress(OSError), open(PUTOFF, errors="replace") as f:
        rows += (l.rstrip("\n").split("\t") for l in f)
    closed = {r[1] for r in rows if r[0] == "closed" and len(r) > 1}
    for n, r in enumerate(rows, 1):
        if r[0] != "closed" and str(n) not in closed:
            try:
                when, _, price, text = r
                jobs, minutes = map(int, price.split("x")) if price else (None, None)
                out.append((n, when, when_is(when), jobs, minutes, text))
            except ValueError:  # not lost, but due now
                out.append((n, "a line nobody can read", 1, 0, 0, " ".join(r)))
    return out


def put(*row):
    """put adds a line to the file and returns its number, whoever else writes."""
    with open(PUTOFF, "a+b", 0) as f:
        f.write(("\t".join(row) + "\n").encode())
        return os.pread(f.fileno(), f.tell(), 0).count(b"\n")


def when_is(when):
    return None if when == "idle" else time.mktime(time.strptime(when, "%Y-%m-%dT%H:%M" if "T" in when else "%Y-%m-%d"))


# ---------------------------------------------------------------- what fits

def place(owed, used, queued, gate_in):
    """place returns for each thing owed why it has to wait, or "". A set of jobs fits when nothing is queued, under half of the runners is taken, its jobs
    have room and, where a gate comes before it would end, that gate's too: so of two big sets the second waits. What needs no runner always fits."""
    out = []
    for _, _, jobs, minutes, _ in owed:
        why = ""
        if jobs != 0:
            n = jobs or 0
            if queued:
                why = f"{queued} jobs are queued"
            elif used >= HALF or used + n > poll.HOSTED_JOBS:
                why = f"{used} of {poll.HOSTED_JOBS} jobs are taken or about to be"
            elif gate_in is not None and (minutes is None or minutes > gate_in) and used + n + GATE_JOBS > poll.HOSTED_JOBS:
                why = "a gate comes before it would end"
            else:
                used += n
        out.append(why)
    return out


def look(procs):
    """look returns the hosted jobs in use and queued, the sets under way, the minutes left of each, what is owed, why each waits, and the next gate:
    its lane, in how many minutes, after which runs."""
    snap, lanes, past = poll.read(ENV), lane.read()["lanes"], history()
    sets = under_way(snap, procs, past)
    # Those that max-parallel holds back wait on their own run, not for a runner.
    held = {str(r["id"]) for r in snap["runs"] if os.path.basename(r["path"]).removesuffix(".yml") in poll.HELD_BACK}
    jobs = [(j["status"], i in held) for i, js in snap["jobs"].items() for j in js if any(l.startswith("ubuntu") for l in j["labels"])]
    using, queued = sum(s == "in_progress" for s, _ in jobs), sum(s not in ("in_progress", "completed") and not h for s, h in jobs)
    owed, soon = items(lanes, sets, past, procs)
    rest = {w: left(past[w[1]], sets[w][0]) if w[1] in past else None for w in sets}
    # A stack's gate comes when its last run ends, None for unknown.
    each = {n: [rest.get((lanes[n]["branch"].replace("/", "-"), k)) for k in kinds] for n, kinds in soon.items()}
    nxt = min(((n, None if None in e else max(e), soon[n]) for n, e in each.items()), key=lambda e: math.inf if e[1] is None else e[1], default=None)
    waits = place(owed, using + queued + sum(c for _, c in sets.values()), queued, nxt[1] if nxt else None)
    return using, queued, sets, rest, owed, waits, nxt


# ---------------------------------------------------------------- the watchdog

def speak(said, now, idle, keys):
    """speak returns the keys to tell of, "" for none, and remembers it in said: {"open": those told, "told": {key: when}}. What was told is not told
    again within the hour; while the runners stay idle the same words stand, so that the watchdog sees one finding."""
    told = said["told"] = {k: t for k, t in said.get("told", {}).items() if now - t < HOUR}
    if not idle or not keys:
        said["open"] = ""
    elif news := [k for k in keys if k not in told]:
        said["open"] = ", ".join(news[:3]) + (f" and {len(news) - 3} more" if len(news) > 3 else "")
        told.update({k: now for k in keys})
    return said["open"]


def idle_since(rows, now):
    """idle_since says for how long, by the lines of ci-util.tsv up to now, under half of the hosted jobs were in use and none queued: 0 when it is not
    so in the last one or the lines end 25 minutes ago."""
    first = last = now
    for at, using, queued in reversed(rows):
        if using >= HALF or queued or last - at > 1500:
            break
        first = last = at
    return now - first


def util():
    c = []
    with contextlib.suppress(FileNotFoundError), open(f"{RUNS}/ci-util.tsv", errors="replace") as f:
        c = [l.split("\t") for l in f if l[:2] == "20"]
    return [(time.mktime(time.strptime(r[0][:16], "%Y-%m-%dT%H:%M")), int(r[1]), int(r[2])) for r in c if r[1].isdigit() and r[2].isdigit()]


def cases(dry):
    def room(lanes, procs):
        memory = poll.load(MEMORY, {})
        with contextlib.suppress(poll.Old):  # requests tells that
            try:
                using, queued, _, _, owed, waits, _ = look(procs)
            except SystemExit as e:  # lane.py's stop, which would end the watchdog's pass
                raise OSError(str(e)) from e
            fits = [o for o, why in zip(owed, waits) if not why]
            idle = using < HALF and not queued and idle_since(util()[-20:], time.time()) >= 570  # a pass every 10 minutes
            who = speak(memory.setdefault("said", {}), time.time(), idle, [o[0] for o in fits])
            if not dry:
                poll.save(MEMORY, memory)
            if who:
                yield who, f"{using} of {poll.HOSTED_JOBS} hosted jobs in use, none queued, and owed: " + "; ".join(f"{t}: {c}" for c, t, *_ in lines(fits, [""] * len(fits))[:3]) + ". All of it: scripts/dev/next.py"

    def putoff(lanes, procs):
        yield from ((f"number {n}", f"its time came, {when}: {text}. scripts/dev/next.py done {n} closes it") for n, when, at, _, _, text in put_off() if at and at <= time.time())
    return room, putoff


# ---------------------------------------------------------------- the page

def lines(owed, waits):
    """lines returns what is owed as (command, what, cost, why it waits), things with one command in one."""
    out = {}
    for (_, text, jobs, minutes, command), why in zip(owed, waits):
        price = "" if jobs == 0 else "cost unknown" if jobs is None or minutes is None else f"{jobs} jobs x {minutes:.0f} min"
        out.setdefault((command, price, why), []).append(text)
    return [(c, ", ".join(t[:4]) + (f" and {len(t) - 4} more" if len(t) > 4 else ""), price, why) for (c, price, why), t in out.items()]


def show():
    using, queued, sets, rest, owed, waits, nxt = look(lane.processes())
    line = f"HOSTED  {using} in use, {queued} queued, {max(0, poll.HOSTED_JOBS - using - queued)} free"
    if nxt:
        line += (" for a time unknown" if nxt[1] is None else f" for about {nxt[1]:.0f} min") + f", then {nxt[0]}'s gate, once its {' and '.join(sorted(nxt[2]))} passed"
    print(line + (f"; {len(sets)} sets under way, the oldest:" if len(sets) > 3 else ""))
    for (who, kind), (began, come) in sorted(sets.items(), key=lambda s: -s[1][0])[:3]:
        e = rest[who, kind]
        print(f"  {who} {kind}, {began:.0f} min in: " + (f"about {e:.0f} min left" if e is not None else "what is left is unknown") + (f", {come} jobs to come" if come else ""))
    print("OWED" if owed else "OWED  nothing that the tools can see")
    rows = lines(owed, waits)
    for command, text, price, why in rows[:6]:
        print(f"  {'WAIT' if why else 'now '}  {text}{price and '; ' + price}: {command}{why and f' ({why})'}")
    if len(rows) > 6:
        print(f"  and {len(rows) - 6} more: {'; '.join(t for _, t, *_ in rows[6:])}"[:240])
    later = sorted((p for p in put_off() if p[2] and p[2] > time.time()), key=lambda p: p[2])
    if later:
        print(f"PUT OFF  {'; '.join(f'{when} {text[:60]} (number {n})' for n, when, *_, text in later[:3])}" + (f"; and {len(later) - 3} more" if len(later) > 3 else ""))


def main(a):
    refuse_on_cloud(ENV)
    if not a:
        try:
            show()
        except poll.Old as e:
            sys.exit(f"next: {e}")
    elif a[0] == "later" and len(a) > 2:
        price = a[2] if re.fullmatch(r"\d+x\d+", a[2]) else ""
        text = " ".join(" ".join(a[3 if price else 2:]).split()) or sys.exit(__doc__)
        try:
            when_is(a[1])
        except ValueError:
            sys.exit(f"next: no date: {a[1]}\n{__doc__}")
        print(f"next: number {put(a[1], f'{time.time():.0f}', price, text)}, {a[1]}: {text}")
    elif a[0] == "done" and len(a) == 2 and a[1].isdigit():
        gone = next((p for p in put_off() if p[0] == int(a[1])), None) or sys.exit(f"next: no open number {a[1]}")
        put("closed", str(gone[0]))
        print(f"next: closed: {gone[5]}")
    else:
        sys.exit(__doc__)


if __name__ == "__main__":
    main(sys.argv[1:])
