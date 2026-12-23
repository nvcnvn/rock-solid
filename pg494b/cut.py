#!/usr/bin/env python3
"""cut.py PGLOG FROM TO: PostgreSQL's log between two times of day (UTC), without statements, debug lines but archived
segments, and the suite's own pg_isready probes; a run of like errors is one line with its count."""
import re, sys
p, a, b = sys.argv[1:4]
last, n, held = None, 0, ""
def flush():
    if n > 1: print(f"    ... {n - 1} more like it, the last: {held[:23]}")
for l in open(p, errors="replace"):
    if not re.match(r"\d{4}-\d\d-\d\d ", l) or not a <= l[11:23] < b: continue
    if re.search(r'STATEMENT:|role "rsrun"|DETAIL:  (Consistent|The postmaster)|HINT:|DEBUG:  (?!redo record|checkpoint record)|file=base', l): continue
    k = re.sub(r"\d+", "N", re.sub(r"^\S+ \S+ UTC \[\d+\] ", "", l)) if re.search("ERROR|FATAL|WARNING|could not fsync", l) else l
    k = re.sub(r'"\S*"', "F", k)
    if k == last: n += 1; held = l; continue
    flush(); print(l.rstrip()[:240]); last, n = k, 1
flush()
