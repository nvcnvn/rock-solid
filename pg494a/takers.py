#!/usr/bin/env python3
"""takers.py KEEPDIR EVIDENCEDIR: joins each failed round's lost-rows.txt with kills.py: the kill that opened each window rows
were lost in, how long after it their blocks were written again (the
time of the last commit before that record), and what the server did."""
import collections, glob, os, re, subprocess, sys
from datetime import datetime as D

here = os.path.dirname(os.path.abspath(__file__))
for e in sorted(glob.glob(f"{sys.argv[2]}/run*-round*-*")):
    run, rnd, ph = re.search(r"(run\d)-round(\d)-(\w+)$", e).groups()
    g = glob.glob(f"{sys.argv[1]}/{run}/rounds.*-{rnd}-{ph}")
    if not g:
        continue
    kills = [l.split(" ", 1) for l in subprocess.run(["python3", f"{here}/kills.py", g[0]], capture_output=True, text=True).stdout.splitlines()]
    rows, first = collections.Counter(), {}
    for l in open(f"{e}/lost-rows.txt"):
        m = re.match(r"\w+ +\w+ blk \d+: (\d+) rows.*; then \w+ at \S+ tx \d+ about (\S+);", l)
        if m:
            k = max(k for k, _ in kills if k <= m[2])
            rows[k] += int(m[1])
            first[k] = min(first.get(k, m[2]), m[2])
    for k, n in sorted(rows.items()):
        s = (D.strptime(first[k], "%H:%M:%S.%f") - D.strptime(k, "%H:%M:%S.%f")).total_seconds()
        print(f"{run} round {rnd} {ph}: {n} rows after the kill of {k}, the first block written again {s:.1f} s after it or a little later; {dict(kills)[k].strip()}")
