#!/usr/bin/env python3
"""window.py LOGSDIR...: how long other backends lived after a PANIC by a failed fsync, which tells the loss and so ends the
EIO of reads: from the PANIC's line to "all server processes terminated"; what PANICked; and each recovery's end."""
import collections, datetime, re, statistics, sys
ts = lambda s: datetime.datetime.strptime(s, "%Y-%m-%d %H:%M:%S.%f").timestamp()
w, what, rec, seen = [], collections.Counter(), collections.Counter(), set()
for d in sys.argv[1:]:
    t0 = None
    # A run's phases share one log, so each copy holds the ones before it.
    for l in open(d + "/pg.log", errors="replace"):
        if not re.match(r"\d{4}-\d\d-\d\d \d\d:\d\d:\d\d\.\d{3}", l) or l in seen: continue
        seen.add(l)
        t = ts(l[:23])
        if "PANIC: " in l:
            what[re.sub(r"\d+", "N", re.sub(r'"[^"]*pg_wal[^"]*"|file "pg_wal.*?"|log file [0-9A-F]+', "WAL", l.split("PANIC: ")[1].strip()))] += 1
            t0 = t0 or t
        elif "all server processes terminated" in l and t0: w.append((t - t0, l[11:23])); t0 = None
        elif "starting PostgreSQL" in l: t0 = None; rec["postmaster started"] += 1
        elif "redo starts" in l: rec["redo started"] += 1
        elif "redo done" in l: rec["redo done"] += 1
        elif "shutting down due to startup process failure" in l or "aborting startup" in l: rec["ended the postmaster"] += 1
        elif re.search(r"FATAL:.*(Input/output error)", l): rec["FATAL by EIO"] += 1
        elif re.search(r"invalid page|unexpected|WARNING:.*page|corrupt", l): rec[re.sub(r"\d+", "N", l[24:].split("] ", 1)[-1].strip())[:90]] += 1
print("PANICs:", dict(what)); print("recoveries:", dict(rec))
if w: v = [x[0] * 1000 for x in w]; print(f"from PANIC to the end of every process: {len(v)} times, median {statistics.median(v):.0f} ms, longest {max(v):.0f} ms at {max(w)[1]}")
