#!/usr/bin/env python3
"""preempt.py [--act] [--selftest]: GitHub Actions has no job priority, so this adds it by cancelling.
One pass per call, with --act the one that asks GitHub for all the tools (poll.py); dry-run (print decisions, cancel nothing) unless --act. Classes, highest first:
  0 gate, and posix/maelstrom/getting-started on a gate/ branch; 0.5 the public suites started by hand
  (suite-*.yml, at most 15 jobs), never cancelled; 1 agents' try and try/ models (tryrun, deeprun, boxrun's
  spill); 2 nightly models/conform/sqlite/retriage and the rest of posix/maelstrom/getting-started; 3 sweep.
  release, pages and anything else are never cancelled and never ask for room. Nor is the daily run of a suite whose health
  figure counts each night (posix, sqlite, conform, maelstrom, getting-started on a schedule on main): it asks for room as a
  nightly, and holds its slots against a gate, which waits for it. Nightly models is cancelled and rerun.
Per runner pool (hosted, and each label of the list of machines), jobs of class 0-2 queued over GRACE ask lower classes for room:
the cheapest runs first (lowest class, then most slots freed per job-minute lost), only as many slots as are missing.
Sweep goes anytime, and a try run whose running jobs are all on self-hosted runners; a try or nightly run otherwise only if each of its running jobs has more than 10 (try) or 30 (nightly) minutes
left by its job name's median successful duration (unknown history: kept). A cancelled try or nightly run is rerun (failed
and cancelled jobs) once its pools have no higher class queued; sweep is not (its schedule reruns it). The state file keeps
each run to one cancel and one rerun. While a run is held, runs/preempt-held/<id> tells ghrun_wait to keep waiting; a waiter
that runs it elsewhere (boxrun) removes the file, and the run is dropped, not rerun: whoever takes the file first owns the run."""
import json, os, statistics, subprocess, sys, time
from collections import Counter, defaultdict
from datetime import datetime

import poll
from machines import runners

ENV = dict(l.split("=", 1) for l in subprocess.run([os.path.join(os.path.dirname(os.path.abspath(__file__)), "env.sh")],
                                                   capture_output=True, text=True, check=True).stdout.splitlines())
R = ENV["repo"]
H = ENV["state"]
CLASSES = tuple(runners(ENV))
GRACE, MAX_CANCELS = 180, 5
JOB_LEFT, NIGHTLY_LEFT, SUNK, NO_HIST_SUNK = 600, 1800, 900, 600
WAITS_ON_RUN = {"suite-xfstests": 3, "suite-xfstests-nfs": 2, "suite-fsx-bad-disk": 1, "suite-planted": 1, "suite-jepsen": 1, "models": 5, "sqlite": 2, "retriage": 3}  # max-parallel: queued past it waits on the run, not a runner
HIST_AGE = 6 * 3600
NAMES = {0: "gate", 0.5: "suite", 1: "try", 2: "nightly", 3: "sweep"}
DAILY = ("posix", "sqlite", "conform", "maelstrom", "getting-started")


def ts(s):
    return datetime.fromisoformat(s.replace("Z", "+00:00")).timestamp() if s else None


def pool(labels):
    s = set(labels)
    for c in CLASSES:
        if c in s:
            return c
    return "hosted" if any(l.startswith("ubuntu") for l in s) else "other"


def run_of(r):
    wf = os.path.basename(r["path"].split("@")[0]).removesuffix(".yml")
    br, name = r["head_branch"], r.get("name") or ""
    if wf in ("try", "models") and br == "main" and len(name.split()) > 1:
        br = name.split()[1]
    return {"id": r["id"], "wf": wf, "branch": br, "created": ts(r["created_at"]), "klass": klass(wf, br),
            "daily": wf in DAILY and br == "main" and r.get("event") == "schedule"}


def klass(wf, br):
    if wf == "gate" or (wf in ("posix", "maelstrom", "getting-started") and br.startswith("gate/")):
        return 0
    if wf.startswith("suite-"):
        return 0.5
    if wf == "try" or (wf == "models" and br.startswith("try/")):
        return 1
    if wf in ("models", "conform", "conform-explore", "sqlite", "retriage", "posix", "maelstrom", "getting-started"):
        return 2
    return 3 if wf == "sweep" else None


def medians(durs):
    """medians {(wf, job name): [s]} keyed "wf/name" and, for a matrix job, "wf/<name before its ' ('>" as a fallback."""
    by = defaultdict(list)
    for (wf, name), d in durs.items():
        by[f"{wf}/{name}"] += d
        if " (" in name:
            by[f"{wf}/{name.split(' (')[0]}"] += d
    return {k: statistics.median(v) for k, v in by.items()}


def job_of(j, now):
    created, started, done = ts(j["created_at"]), ts(j["started_at"]), ts(j["completed_at"])
    if j["status"] == "in_progress":
        st = "running"
    elif j["status"] in ("queued", "waiting", "pending", "requested"):
        st = "queued"
    else:
        st = "done"
    return {"run": j["run_id"], "name": j["name"], "pool": pool(j["labels"]), "status": st, "created": created,
            "started": started if st == "running" else None, "done": done}


def decide(runs, jobs, cap, hist, state, now):
    """Pure: runs and jobs (dicts as run_of/job_of make), cap {pool: slots}, hist {"wf/job": median s}, state {"runs":
    {id: entry}}. Returns (cancels, requeues, holds): cancels [(run, pools, reason)], requeues [(id, reason)], holds [reason]."""
    by_id = {r["id"]: r for r in runs}
    seen = state["runs"]
    by_run = defaultdict(list)
    for j in jobs:
        if j["run"] in by_id and j["status"] != "done":
            by_run[j["run"]].append(j)
    # Queued jobs past a run's max-parallel wait on their run, not for a runner.
    waiting = []
    for rid, js in by_run.items():
        r = by_id[rid]
        q = sorted((j for j in js if j["status"] == "queued"), key=lambda j: j["created"])
        lim = WAITS_ON_RUN.get(r["wf"])
        if lim is not None:
            q = q[:max(0, lim - sum(j["status"] == "running" for j in js))]
        waiting += [(r, j) for j in q]
    running = Counter(j["pool"] for js in by_run.values() for j in js if j["status"] == "running")

    def protect(r):
        if r.get("daily"):
            return "a daily run, never cancelled"
        if r["klass"] == 0.5:
            return "a public suite, never cancelled"
        if r["klass"] == 3:
            return None
        ends = []
        for j in by_run[r["id"]]:
            # tryrun puts a try job on a self-hosted runner only while the gate plan counts it free, and the plan counts a
            # running job there as 300 s: a gate job queued behind it waits on it, so it is rerun rather than let finish.
            if j["status"] != "running" or (r["klass"] == 1 and j["pool"] != "hosted"):
                continue
            ran = now - j["started"]
            # Sunk work is the cost: a job that has run a while is let finish, however long it may still take.
            if ran > SUNK:
                return f"{j['name']} ran {ran / 60:.0f} min"
            med = hist.get(f"{r['wf']}/{j['name']}") or hist.get(f"{r['wf']}/{j['name'].split(' (')[0]}")
            if med is None:
                if ran > NO_HIST_SUNK:
                    return f"{j['name']} ran {ran / 60:.0f} min, no history"
                continue
            left = med - ran
            # Past 1.5 times its median a job's estimate is spent: it is not known to be about to finish.
            if -med / 2 < left <= JOB_LEFT:
                return f"{j['name']} ends in ~{max(0, left) / 60:.0f} min"
            ends.append(max(0, left))
        if r["klass"] == 2 and all(j["status"] == "running" for j in by_run[r["id"]]) and max(ends, default=0) <= NIGHTLY_LEFT:
            return f"the run ends in ~{max(ends, default=0) / 60:.0f} min"
        return None

    cancels, holds, chosen = [], [], set()
    for p in sorted(cap):
        free = cap[p] - running[p]
        mine = [(r, j) for r, j in waiting if j["pool"] == p]
        for c in (0, 0.5, 1, 2):
            demand = [j for r, j in mine if r["klass"] is not None and r["klass"] <= c and now - j["created"] >= GRACE
                      and not (str(r["id"]) in seen and not seen[str(r["id"])].get("done"))]
            if not demand:
                continue
            oldest = min(j["created"] for j in demand)
            lower = [r for r in runs if r["klass"] is not None and r["klass"] > c]

            def ahead(r):
                return sum(j["created"] < oldest for rr, j in mine if rr is r)

            def inpool(r):
                return sum(j["status"] == "running" and j["pool"] == p for j in by_run[r["id"]])

            # Runs already cancelled and still stopping free their slots on their own.
            freeing = sum(inpool(r) + ahead(r) for r in lower if str(r["id"]) in seen or r["id"] in chosen)
            need = len(demand) + sum(ahead(r) for r in lower if str(r["id"]) not in seen and r["id"] not in chosen) \
                - max(0, free) - freeing
            if need <= 0:
                continue
            cands, kept = [], []
            for r in lower:
                if str(r["id"]) in seen or r["id"] in chosen:
                    continue
                gain = inpool(r) + ahead(r)
                if not gain:
                    continue
                why = protect(r)
                if why:
                    kept.append(f"{r['id']} {r['wf']} {r['branch']} ({why})")
                    continue
                lost = sum((now - j["started"]) / 60 for j in by_run[r["id"]] if j["status"] == "running")
                cands.append((-r["klass"], -gain / (lost + 1), r, gain, lost))
            cands.sort(key=lambda x: x[:2])
            for _, _, r, gain, lost in cands:
                if need <= 0 or len(cancels) >= MAX_CANCELS:
                    break
                need -= gain
                chosen.add(r["id"])
                pools = sorted({j["pool"] for j in by_run[r["id"]]})
                cancels.append((r, pools, f"{p}: {len(demand)} {NAMES[c]}-or-higher jobs queued, oldest {(now - oldest) / 60:.0f} min; "
                                f"cancel {NAMES[r['klass']]} run {r['id']} {r['wf']} {r['branch']}: frees {inpool(r)} running + "
                                f"{ahead(r)} queued ahead, loses {lost:.0f} job-min ({gain / (lost + 1):.2f} slots/lost min, "
                                f"best of {len(cands)})"))
            if need > 0 and not any(h.startswith(p + ":") for h in holds):
                holds.append(f"{p}: {len(demand)} {NAMES[c]}-or-higher jobs queued, oldest {(now - oldest) / 60:.0f} min, "
                             f"{need} short; kept " + ("; ".join(kept) if kept else "nothing lower to cancel"))

    requeues = []
    active = {r["id"] for r in runs}
    for rid, e in seen.items():
        if e.get("done") or e["klass"] == 3 or int(rid) in active:
            continue
        newer = [r for r in runs if r["wf"] == e["wf"] and r["branch"] == e["branch"] and r["id"] > int(rid)]
        if newer:
            requeues.append((rid, f"drop {rid} {e['wf']} {e['branch']}: newer run {newer[0]['id']} on its branch"))
            continue
        busy = [p for r, j in waiting if r["klass"] is not None and r["klass"] < e["klass"] for p in [j["pool"]] if p in e["pools"]]
        if not busy:
            requeues.append((rid, f"rerun {NAMES[e['klass']]} run {rid} {e['wf']} {e['branch']}: no higher class queued in "
                                  f"{','.join(e['pools'])}, held {(now - e['at']) / 60:.0f} min"))
    return cancels, requeues, holds


# ---------------------------------------------------------------- live

def gh(*args, timeout=60):
    p = subprocess.run(["gh", *args], capture_output=True, text=True, timeout=timeout)
    return p.returncode, p.stdout, p.stderr.strip()


def api(path):
    rc, out, _ = gh("api", path)
    return json.loads(out) if rc == 0 and out else {}


def load(path, default):
    try:
        with open(path) as f:
            return json.load(f)
    except (OSError, ValueError):
        return default


def save(path, obj):
    tmp = path + ".tmp"
    with open(tmp, "w") as f:
        json.dump(obj, f)
    os.replace(tmp, path)


def history():
    path = f"{H}/runs/preempt-hist.json"
    h = load(path, {})
    if time.time() - h.get("at", 0) < HIST_AGE:
        return h["median"]
    durs = defaultdict(list)
    for wf in ("try", "models", "conform", "conform-explore", "sqlite", "retriage", "posix", "maelstrom", "getting-started"):
        for r in api(f"repos/{R}/actions/workflows/{wf}.yml/runs?status=completed&per_page=15").get("workflow_runs", []):
            for j in api(f"repos/{R}/actions/runs/{r['id']}/jobs?per_page=100").get("jobs", []):
                if j["conclusion"] == "success" and j["started_at"] and j["completed_at"]:
                    durs[wf, j["name"]].append(ts(j["completed_at"]) - ts(j["started_at"]))
    med = medians(durs)
    save(path, {"at": time.time(), "median": med})
    return med


def cancel(r, why):
    """cancel cancels run r only while GitHub still names it r's workflow and branch and it has not completed, logs the
    cancel to runs/cancelled.log, and returns a note for the log line when it cancelled nothing."""
    now = api(f"repos/{R}/actions/runs/{r['id']}")
    cur = run_of(now) if now else {}
    if (cur.get("wf"), cur.get("branch")) != (r["wf"], r["branch"]) or now.get("status") == "completed":
        return f" [not cancelled: run is {cur.get('wf')} {cur.get('branch')} {now.get('status')}]"
    rc, _, err = gh("run", "cancel", str(r["id"]), "-R", R)
    if rc:
        return f" [cancel failed: {err[:120]}]"
    with open(f"{H}/runs/cancelled.log", "a") as f:
        f.write(f"{time.strftime('%Y-%m-%dT%H:%M:%SZ', time.gmtime())} preempt: cancelled run {r['id']} {r['wf']} {r['branch']}: {why}\n")
    return ""


def live(act):
    now = time.time()
    stamp = time.strftime("%Y-%m-%dT%H:%M:%S%z")
    mode = "ACT" if act else "DRY"
    say = lambda m: print(f"{stamp} {mode} {m}", flush=True)
    try:
        snap = poll.poll(ENV | {"state": H}) if act else poll.read(ENV | {"state": H})
    except (poll.Refused, poll.Old) as e:
        return say(f"skip: {e}")
    if snap["left"] < 1000:
        return say(f"skip: {snap['left']} API calls left this hour")
    spath = f"{H}/runs/preempt-state{'' if act else '-dry'}.json"
    state = load(spath, {"runs": {}})
    state["runs"] = {k: e for k, e in state["runs"].items() if now - e["at"] < 2 * 86400}
    cap = {"hosted": poll.HOSTED_JOBS}
    for r in snap["runners"]:
        if r["status"] == "online":
            p = pool(l["name"] for l in r["labels"])
            cap[p] = cap.get(p, 0) + 1
    runs = [r for r in map(run_of, (r for r in snap["runs"] if r["status"] in ("queued", "in_progress"))) if r["klass"] is not None]
    jobs = [job_of(j, now) for r in runs for j in snap["jobs"].get(str(r["id"]), [])]
    cancels, requeues, holds = decide(runs, jobs, cap, history(), state, now)
    os.makedirs(f"{H}/runs/preempt-held", exist_ok=True)
    for r, pools, why in cancels:
        state["runs"][str(r["id"])] = {"at": now, "wf": r["wf"], "branch": r["branch"], "klass": r["klass"], "pools": pools}
        if act:
            if r["klass"] != 3:
                open(f"{H}/runs/preempt-held/{r['id']}", "w").close()
            why += cancel(r, why)
        say(why)
    for rid, why in requeues:
        state["runs"][rid]["done"] = now
        hold = f"{H}/runs/preempt-held/{rid}"
        if act and why.startswith("rerun"):
            # Whoever takes the hold first owns the run: a waiter removes it to run the run elsewhere. Renamed, it still
            # holds ghrun_wait's other waiters until the rerun has started.
            try:
                os.rename(hold, hold + ".rerun")
            except OSError:
                why = f"drop {rid} {state['runs'][rid]['wf']} {state['runs'][rid]['branch']}: its waiter lifted the hold first"
            else:
                rc, _, err = gh("run", "rerun", rid, "--failed", "-R", R)
                if rc:
                    rc, _, err = gh("run", "rerun", rid, "-R", R)
                why += "" if rc == 0 else f" [rerun failed: {err[:120]}]"
        if act:
            for f in (hold, hold + ".rerun"):
                try:
                    os.remove(f)
                except OSError:
                    pass
        say(why)
    for why in holds:
        say("hold " + why)
    save(spath, state)


# ---------------------------------------------------------------- self-check

def selftest():
    now = 100000.0
    mk = lambda i, wf, br: {"id": i, "wf": wf, "branch": br, "created": now - 9000, "klass": klass(wf, br)}
    runs = [mk(1, "gate", "gate/a"), mk(2, "sweep", "main"), mk(3, "try", "try/x"), mk(4, "models", "main"),
            mk(5, "conform", "main"), mk(6, "sweep", "main"), mk(7, "release", "main")]
    J = lambda r, n, p, st, started=None, created=now - 3000: {"run": r, "name": n, "pool": p, "status": st,
                                                               "created": created, "started": started}
    jobs = [J(1, "seeds (1)", "hosted", "queued", created=now - 600), J(1, "seeds (2)", "hosted", "queued", created=now - 600),
            J(1, "seeds (3)", "hosted", "queued", created=now - 60),            # inside the grace: not demand
            J(2, "seeds", "hosted", "running", now - 200),                       # sweep: always cancellable
            J(3, "try", "hosted", "running", now - 600),                         # try: ~5 min left, kept
            J(4, "deep (a)", "hosted", "running", now - 600),                    # nightly: ~150 min left, cancellable
            J(5, "traces", "sys2", "running", now - 3000),                       # nightly elsewhere
            J(6, "seeds", "hosted", "queued", created=now - 900),                # queued ahead of the gate's oldest
            J(7, "publish", "hosted", "running", now - 100)]
    hist = {"try/try": 900, "models/deep (a)": 9600, "conform/traces": 3600}
    cap = {"hosted": 4, "sys2": 1}
    c, rq, holds = decide(runs, jobs, cap, hist, {"runs": {}}, now)
    ids = [r["id"] for r, _, _ in c]
    # need = 2 waiting + 1 ahead - 0 free = 3: both sweeps (2 slots) first, then the nightly; never try, gate or release.
    assert ids[:2] in ([2, 6], [6, 2]) and ids[2:] == [4], (ids, holds)
    assert not holds and not rq
    # A public suite is never cancelled, not even for a gate; one that waits gets room from the sweep, then from a young try run.
    suite = [mk(1, "gate", "gate/a"), mk(8, "suite-xfstests", "main"), mk(3, "try", "try/x"), mk(2, "sweep", "main")]
    c, _, holds = decide(suite[:2], [J(1, "seeds (1)", "hosted", "queued", created=now - 600), J(8, "xfstests", "hosted", "running", now - 60)],
                         {"hosted": 1}, {}, {"runs": {}}, now)
    assert not c and "never cancelled" in holds[0], (c, holds)
    room = [J(8, "xfstests (1)", "hosted", "queued", created=now - 600), J(8, "xfstests (2)", "hosted", "queued", created=now - 600),
            J(3, "try", "hosted", "running", now - 60), J(2, "seeds", "hosted", "running", now - 60)]
    assert [r["id"] for r, _, _ in decide(suite[1:], room, {"hosted": 2}, {"try/try": 3000}, {"runs": {}}, now)[0]] == [2, 3]
    # A try run waiting as long gets nothing from a suite.
    c, _, _ = decide(suite[1:3], [J(3, "try", "hosted", "queued", created=now - 600), J(8, "xfstests", "hosted", "running", now - 60)], {"hosted": 1}, {}, {"runs": {}}, now)
    assert not c, c
    # Within its last 30 min a nightly is kept; with nothing else to cancel the pool holds and says why.
    hist2 = dict(hist, **{"models/deep (a)": 600 + 1500})
    c, _, holds = decide(runs, jobs, cap, hist2, {"runs": {}}, now)
    assert [r["id"] for r, _, _ in c] in ([2, 6], [6, 2]) and len(holds) == 1 and "ends in" in holds[0], holds
    # Free slots cover the demand: nothing cancelled.
    c, _, holds = decide(runs, jobs, {"hosted": 9, "sys2": 1}, hist, {"runs": {}}, now)
    assert not c and not holds, (c, holds)
    # A cancelled try run is rerun only once no gate job waits in its pool, and never twice; sweep is never rerun.
    st = {"runs": {"3": {"at": now - 900, "wf": "try", "branch": "try/x", "klass": 1, "pools": ["hosted"]},
                   "2": {"at": now - 900, "wf": "sweep", "branch": "main", "klass": 3, "pools": ["hosted"]}}}
    rest = [r for r in runs if r["id"] not in (2, 3)]
    c, rq, _ = decide(rest, [j for j in jobs if j["run"] not in (2, 3)], cap, hist, st, now)
    assert not rq and 3 not in [r["id"] for r, _, _ in c]
    c, rq, _ = decide([r for r in rest if r["id"] != 1], [j for j in jobs if j["run"] not in (1, 2, 3)], cap, hist, st, now)
    assert [x for x, _ in rq] == ["3"] and rq[0][1].startswith("rerun"), rq
    st["runs"]["3"]["done"] = now
    assert not decide([], [], cap, hist, st, now)[1]
    # A try job long past its median is no longer known to be about to finish; a matrix job falls back to its prefix.
    over = {"try/try": 300, "models/deep": 9600, "conform/traces": 3600}
    c, _, _ = decide(runs, jobs, {"hosted": 2, "sys2": 1}, over, {"runs": {}}, now)
    assert [r["id"] for r, _, _ in c][2:] == [4] and "best of 4" in c[2][2], c  # try eligible, nightly cheaper to lose
    # Sunk work: a try job that has run past 15 min is kept whatever its history says (12-08 21:17: a deep run 205 min in);
    # one with no history is kept past 10 min, and cancellable before.
    long = [J(1, "seeds (1)", "hosted", "queued", created=now - 600), J(3, "deep (new.cfg)", "hosted", "running", now - 205 * 60)]
    c, _, holds = decide(runs[:3], long, {"hosted": 1}, {"try/deep": 1320}, {"runs": {}}, now)
    assert not c and "ran 205 min" in holds[0], (c, holds)
    for ran, kept in ((11 * 60, True), (9 * 60, False)):
        long[1]["started"] = now - ran
        c, _, holds = decide(runs[:3], long, {"hosted": 1}, {}, {"runs": {}}, now)
        assert (not c and "no history" in holds[0]) if kept else [r["id"] for r, _, _ in c] == [3], (ran, c, holds)
    # A try job on a self-hosted runner that a gate job waits for is cancelled however long it ran: tryrun places it there
    # only while the gate plan counts the runner free, and the plan counts a running job as 300 s.
    mac = [J(1, "models (a)", "rs-mac", "queued", created=now - 600), J(3, "try (0)", "rs-mac", "running", now - 40 * 60)]
    c, _, holds = decide(runs[:3], mac, {"hosted": 20, "rs-mac": 1}, {}, {"runs": {}}, now)
    assert [r["id"] for r, _, _ in c] == [3] and c[0][1] == ["rs-mac"], (c, holds)
    # A newer run on the same branch drops the rerun (a rerun would cancel it through the concurrency group).
    st["runs"]["3"].pop("done")
    assert decide([mk(9, "try", "try/x")], [], cap, hist, st, now)[1][0][1].startswith("drop")
    # Gate jobs are never cancelled and models jobs past max-parallel are not demand.
    runs2 = [mk(1, "gate", "gate/a"), mk(4, "models", "try/y")]
    jobs2 = [J(1, "test", "hosted", "running", now - 99)] + [J(4, f"deep ({i})", "hosted", "queued", created=now - 900)
                                                           for i in range(8)] + \
            [J(4, f"deep (r{i})", "hosted", "running", now - 10) for i in range(5)]
    assert decide(runs2, jobs2, {"hosted": 6}, hist, {"runs": {}}, now) == ([], [], [])
    # A scheduled daily suite on main is never room for a gate, however cheap; dispatched, or nightly models, it is.
    raw = lambda i, wf, ev: run_of({"id": i, "path": f".github/workflows/{wf}.yml", "head_branch": "main", "name": wf, "created_at": None, "event": ev})
    jobs3 = [J(1, "seeds (1)", "hosted", "queued", created=now - 600), J(8, "suite", "hosted", "running", now - 60)]
    for wf, ev, cancelled in (("posix", "schedule", False), ("sqlite", "schedule", False), ("posix", "workflow_dispatch", True),
                              ("models", "schedule", True)):
        c, _, holds = decide([mk(1, "gate", "gate/a"), raw(8, wf, ev)], jobs3, {"hosted": 1}, {f"{wf}/suite": 9000}, {"runs": {}}, now)
        assert [r["id"] for r, _, _ in c] == ([8] if cancelled else []), (wf, ev, c)
        assert cancelled or "8 " + wf + " main (a daily run, never cancelled)" in holds[0], holds
    # cancel re-reads the run and leaves it when GitHub names another workflow or branch, or it has ended.
    global api, gh
    sent, real = [], (api, gh)
    gh = lambda *a, **k: (sent.append(a[2]), (1, "", "stub"))[1]
    gate = {"id": 7, "path": ".github/workflows/gate.yml", "head_branch": "gate/a", "created_at": None, "status": "in_progress"}
    try:
        for live_run in (gate, dict(gate, status="completed"), {}):
            api = lambda path: live_run
            assert cancel(mk(7, "try", "try/x"), "").startswith(" [not cancelled") and not sent, live_run
        api = lambda path: gate
        assert cancel(mk(7, "gate", "gate/a"), "").startswith(" [cancel failed") and sent == ["7"], sent
    finally:
        api, gh = real
    selftest_live()
    print("selftest ok")


def selftest_live():
    """live() with GitHub stubbed: a run cancelled earlier is rerun only while its hold is there when preempt.py takes it,
    whether its waiter lifted the hold before preempt.py ran or while it decided."""
    import tempfile
    global H, api, gh, history, decide
    saved = H, api, gh, history, decide, poll.poll
    tmp = tempfile.TemporaryDirectory()
    H = tmp.name
    hold = f"{H}/runs/preempt-held/3"
    os.makedirs(os.path.dirname(hold))
    reruns = []
    gh = lambda *a: (a[:2] == ("run", "rerun") and reruns.append(a[2]), (0, "", ""))[1]
    poll.poll = lambda env: {"runners": [], "runs": [], "jobs": {}, "left": 5000}
    api = lambda path: {"workflow_runs": [], "jobs": []}
    history = lambda: {}
    try:
        for lift in ("before", "during", "never"):
            with open(f"{H}/runs/preempt-state.json", "w") as f:
                json.dump({"runs": {"3": {"at": time.time(), "wf": "try", "branch": "try/x-box-1", "klass": 1, "pools": ["hosted"]}}}, f)
            if lift != "before":
                open(hold, "w").close()
            decide = (lambda *a, **k: (os.remove(hold), saved[4](*a, **k))[1]) if lift == "during" else saved[4]
            live(True)
            assert reruns == (["3"] if lift == "never" else []) and not os.listdir(os.path.dirname(hold)), (lift, reruns)
    finally:
        H, api, gh, history, decide, poll.poll = saved
        tmp.cleanup()


if __name__ == "__main__":
    a = sys.argv[1:]
    if a[:1] == ["--selftest"]:
        selftest()
    else:
        live("--act" in a)
