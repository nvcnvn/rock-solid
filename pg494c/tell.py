#!/usr/bin/env python3
"""tell.py STRACE...: for each fsync or fdatasync that failed with EIO in a process that then aborted (a PANIC): how long the
other server processes lived after it, and the writes they made in that time, to the file it told of and to the log."""
import datetime, re, statistics, sys
R = re.compile(r"(\d+)\s+(\d+\.\d+) (?:(\w+)\((\d+<([^>]*)>)?(.*)|(\+\+\+ .*))")
hm = lambda t: datetime.datetime.fromtimestamp(t, datetime.timezone.utc).strftime("%H:%M:%S.%f")[:12]
w = []
for p in sys.argv[1:]:
    ev, held = [], {}
    for l in open(p, errors="replace"):
        # A call another process's line cut in two is put together at its end: the time strace gives it leaves out a wait.
        pid = l.split(" ", 1)[0]
        if "<unfinished ...>" in l: held[pid] = l[:l.rindex("<unfinished ...>")]
        r = re.match(r"\d+\s+[\d.]+ <\.\.\. \w+ resumed>(.*)", l)
        if r and pid in held: l = re.sub(r"^(\S+\s+)[\d.]+", lambda m: m[1] + l.split()[1], held.pop(pid)) + re.sub(r"<[\d.]+>\s*$", "", r[1])
        elif "<unfinished ...>" in l: continue
        m = R.match(l)
        if m: ev.append((float(m[2]), m[1], m[3], m[5] or "", m[6] or m[7]))
    ev.sort(key=lambda e: e[0])
    first, end, abrt = {}, {}, {}
    for t, pid, call, f, rest in ev:
        first.setdefault(pid, t)
        if not call:
            end[pid] = t
            if "SIGABRT" in rest: abrt[pid] = t
    # A phase's trace holds every postmaster the suite started; each writes postmaster.pid.
    masters, done = {e[1] for e in ev if e[3].endswith('/postmaster.pid')}, 0
    for t, pid, call, f, rest in ev:
        if call not in ("fsync", "fdatasync") or "= -1 EIO" not in rest or t < done or not 0 <= abrt.get(pid, 0) - t < 2: continue
        d = re.search(r"<([\d.]+)>\s*$", rest)
        t += float(d[1]) if d else 0
        others = [q for q in first if q != pid and q not in masters and first[q] < t and t < end.get(q, 9e12)]
        stop = max([end.get(q, t) for q in others] + [t])
        same = [e for e in ev if t < e[0] <= stop and e[1] in others and e[3] == f and e[2].startswith("pwrite")]
        wal = [e for e in ev if t < e[0] <= stop and e[1] in others and "pg_wal" in e[3] and e[2].startswith("pwrite") and "= -1" not in e[4]]
        w.append(stop - t); done = stop
        print(f"{hm(t)} {'/'.join(f.split('/')[-2:])}: {len(others)} other processes, the last gone after {1000 * (stop - t):.1f} ms; writes to that file {len(same)}, to the log {len(wal)}")
if w: print(f"{len(w)} times, median {1000 * statistics.median(w):.1f} ms, longest {1000 * max(w):.1f} ms")
