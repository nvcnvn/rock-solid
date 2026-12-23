#!/usr/bin/env python3
"""away.py LOGSDIR...: for each phase kept by pg_logs, per kill of the daemon: what its successor's line says, how long
no transaction committed (the longest gap between two commits that ends after the kill and begins before the next), the
PANICs and the failed recoveries, each of which ends the postmaster, in that window; then a line for the phase."""
import datetime, glob, os, re, sys
UTC = datetime.timezone.utc
ts = lambda s: datetime.datetime.strptime(s, "%Y-%m-%d %H:%M:%S.%f").replace(tzinfo=UTC).timestamp()
hm = lambda t: datetime.datetime.fromtimestamp(t, UTC).strftime("%H:%M:%S.%f")[:12]
for d in sys.argv[1:]:
    commits = sorted(int(f[4]) + int(f[5]) / 1e6 for p in glob.glob(d + "/seen/seen.*") for f in (l.split() for l in open(p)) if len(f) > 5)
    if not commits:
        print(d, "no commit"); continue
    log = [(ts(l[:23]), l.rstrip()) for l in open(d + "/pg.log", errors="replace") if re.match(r"\d{4}-\d\d-\d\d \d\d:\d\d:\d\d\.\d{3}", l)]
    start = commits[0] - 1
    kills = [t for t in (ts(l[:23]) for l in open(d + "/kills.log") if "is killed" in l) if t > start]
    met = [tuple(map(int, l.split())) for l in open(d + "/kills.met")]
    log = [x for x in log if x[0] > start]
    panics = [t for t, l in log if "PANIC: " in l]
    n = lambda pat, a, b: sum(1 for t, l in log if a <= t < b and re.search(pat, l))
    end = commits[-1] + 0.001
    exits, why = [], "?"
    for t, l in log:
        if "FATAL: " in l and re.search("could not (read|open|access|extend).*Input/output error", l): why = "read"
        elif "checkpoint request failed" in l: why = "sync"
        elif "due to startup process failure" in l: exits.append((t, why)); why = "?"
    print(f"== {os.path.basename(d)}: {len(commits)} commits, {len(kills)} kills, {sum(m[1] > 0 for m in met)} with unsaved writes, {len(panics)} PANICs, {n('starting PostgreSQL', start, 9e12)} later starts of a postmaster, {len(exits)} recoveries that ended the postmaster: {sum(w == 'read' for _, w in exits)} by a read's EIO, {sum(w == 'sync' for _, w in exits)} by the last checkpoint's, {sum(w == '?' for _, w in exits)} else")
    for i, k in enumerate(kills):
        nxt = kills[i + 1] if i + 1 < len(kills) else end
        gaps = [(b - a, a, b) for a, b in zip(commits, commits[1:]) if b > k and a < nxt]
        g = max(gaps) if gaps else (float("nan"), k, k)
        print(f"  kill {hm(k)} lost files {met[i][1] if i < len(met) else '?'}: no commit for {g[0]:.1f} s from {hm(g[1])} to {hm(g[2])}; until the next kill PANICs {n('PANIC: ', k, nxt)}, EIO lines {n('Input/output error', k, nxt)}, failed recoveries {' '.join(w for t, w in exits if k <= t < nxt) or 0}")
