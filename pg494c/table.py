#!/usr/bin/env python3
"""table.py RUNSDIR [RUN...]: from each run's log and the logs of its phases, one table row per phase: the kills, those
that lost writes, PANICs, starts of a new postmaster after its own exit, the recoveries that ended one, the longest and
median time without a commit after a kill, and what the checks said was lost."""
import datetime, glob, os, re, statistics, sys
UTC = datetime.timezone.utc
ts = lambda s: datetime.datetime.strptime(s, "%Y-%m-%d %H:%M:%S.%f").replace(tzinfo=UTC).timestamp()
STAMP = re.compile(r"\d{4}-\d\d-\d\d \d\d:\d\d:\d\d\.\d{3}")
root, runs = sys.argv[1], sys.argv[2:]
runs = runs or sorted((d for d in os.listdir(root) if d.isdigit()), key=int)
tot = dict.fromkeys("phases kills lost panics exits".split(), 0)
allaway, bad, servers = [], None, 0
print("| Run | Round | Phase | Kills | that lost writes | PANICs | EIO reads / sizes | Recoveries that ended the server | From a kill to the next commit, median (s) / longest time without one (s) | Commits | Result |")
print("|---|---|---|---|---|---|---|---|---|---|---|")
for run in runs:
    out = open(f"{root}/{run}/run{run}.log", errors="replace").read()
    secs = re.split(r"^== pgbench, pgbench-kills:", out, flags=re.M)[1:]
    dirs = sorted((d for d in glob.glob(f"{root}/{run}/logs-*") + glob.glob("/home/rsrun/pk/logs-*") * (not glob.glob(f"{root}/{run}/logs-*"))), key=os.path.getmtime)
    for i, sec in enumerate(secs):
        phase = sec.split("\n")[0].strip()
        rnd = i // 5 + 1
        d = dirs[i] if i < len(dirs) else None
        if not d: continue
        assert f"logs-{rnd}-{phase}." in d, (d, rnd, phase)
        commits = sorted(int(f[4]) + int(f[5]) / 1e6 for p in glob.glob(d + "/seen/seen.*") for f in (l.split() for l in open(p, errors="replace")) if len(f) > 5)
        if not commits: print(f"| {run} | {rnd} | {phase} | no commit |"); continue
        start = commits[0] - 1
        log = [(ts(l[:23]), l) for l in open(d + "/pg.log", errors="replace") if STAMP.match(l)]
        log = [x for x in log if x[0] > start]
        kills = [t for t in (ts(l[:23]) for l in open(d + "/kills.log") if "is killed" in l) if t > start]
        met = [tuple(map(int, l.split())) for l in open(d + "/kills.met")] if phase != "server" else []
        n = lambda pat: sum(1 for t, l in log if re.search(pat, l))
        away, gaps = [], set()
        for j, k in enumerate(kills if phase != "both" else []):
            nxt = kills[j + 1] if j + 1 < len(kills) else commits[-1] + .001
            g = [(b - a, b) for a, b in zip(commits, commits[1:]) if b > k and a < nxt]
            # A kill inside an outage counts from itself to the outage's end.
            if g: away.append(max(g)[1] - k)
            if g: gaps.add(max(g))
        allaway += away
        m = re.search(r"(\d+) transactions seen to commit, (\d+) lost, (\d+) committed unseen, (\d+) twice; balances (.*)", sec)
        g = re.search(r"(\d+) committed, its history row gone", sec)
        s = eval(m[5]) if m else None
        res = "check did not run" if not m else "0 lost" if m[2] == "0" and not g and s and len(set(s)) == 1 and m[4] == "0" else f"LOST {m[2]} + {g[1] if g else 0} history, sums {s}"
        fails = sorted(set(re.findall(rf"^FAILED: .*", out, re.M))) if False else []
        if re.search("the recovery failed", sec): res += "; FINAL RECOVERY FAILED"
        if "PostgreSQL did not come back" in sec: res += "; DID NOT COME BACK"
        if os.path.exists(d + "/kills.bad") and os.path.getsize(d + "/kills.bad"): res += "; kills.bad: " + open(d + "/kills.bad").read().strip()[:200]
        lost = sum(x[1] > 0 for x in met)
        if phase == "server":
            servers = servers + len(commits) if i % 5 else len(commits)
            bad = res if res != "0 lost" else bad if i % 5 else None
            tot["phases"] += 1
            if i % 5 == 1: print(f"| {run} | {rnd} | server, twice | 0 | 0 | {n('PANIC: ')} | 0 / 0 | 0 | - | {servers} | {bad or '0 lost'} |")
            continue
        p, e = n("PANIC: "), n("shutting down due to startup process failure|aborting startup")
        print(f"| {run} | {rnd} | {phase} | {len(met)} | {lost} | {p} | {n('could not read.*Input/output error')} / {n('could not seek.*Input/output error')} | {e} | {f'{statistics.median(away):.1f} / {max(gaps)[0]:.1f}' if away else '-'} | {len(commits)} | {res} |")
        for k, v in zip(tot, (1, len(met), lost, p, e)): tot[k] += v
print("totals", tot, "away median/p90/max", [round(x, 1) for x in (statistics.median(allaway), sorted(allaway)[int(.9 * len(allaway))], max(allaway))] if allaway else None)
