#!/usr/bin/env python3
"""kills.py ROUNDDIR: for each kill of the daemon in a kept round, the files that lost writes and what the server did
next, up to its recovery: checkpoints that completed without one (suspect 1's window), the PANICs, and how long after
the kill the first came."""
import glob, re, sys
from datetime import datetime as D

d = sys.argv[1]
t = lambda s: D.strptime(s, "%Y-%m-%d %H:%M:%S.%f")
pg = [l.rstrip() for l in open(f"{d}/pg-round.log", errors="replace") if re.match(r"\d{4}-", l)]
first = t(pg[0][:23])
kills = [k for k in (t(l[:23]) for l in open(f"{d}/kills.log") if "is killed" in l) if k >= first]
lost = [(D.strptime(m[1], "%Y/%m/%d %H:%M:%S"), int(m[2])) for f in glob.glob(f"{d}/node-1*.log") for l in open(f, errors="replace")
        if (m := re.match(r"(\S+ \S+) .* adopted at .* (\d+) open files with writes lost", l))]
for i, k in enumerate(kills):
    end = kills[i + 1] if i + 1 < len(kills) else D.max
    n = next((n for a, n in sorted(lost) if a >= k.replace(microsecond=0)), "?")
    done, panics, ended = 0, [], "no recovery before the next kill"
    for l in pg:
        at = t(l[:23])
        if not k <= at < end:
            continue
        if "redo starts" in l or "database system was interrupted" in l:
            ended = f"recovery after {(at - k).total_seconds():.1f} s"
            break
        done += "checkpoint complete" in l
        if "PANIC:" in l:
            panics.append(f"{(at - k).total_seconds():.1f} s {l.split('PANIC:')[1].strip().split(': Input')[0]}")
    print(f"{k:%H:%M:%S.%f}"[:12], f"lost {n} files; checkpoints completed {done}; PANIC {panics[0] if panics else 'none'}{f' (+{len(panics) - 1})' if len(panics) > 1 else ''}; {ended}")
