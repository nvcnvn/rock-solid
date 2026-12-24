#!/usr/bin/env python3
"""exercised.py LOGSDIR...: was the open window ever under load? For each PANIC by a data file's fsync, which tells that file's
loss: whether a crash recovery was running, how long before it the last commit was seen, and the errors backends met in between."""
import bisect, collections, datetime, glob, re, sys
UTC = datetime.timezone.utc
ts = lambda s: datetime.datetime.strptime(s, "%Y-%m-%d %H:%M:%S.%f").replace(tzinfo=UTC).timestamp()
c = collections.Counter()
for d in sys.argv[1:]:
    commits = sorted(int(f[4]) + int(f[5]) / 1e6 for p in glob.glob(d + "/seen/seen.*") for f in (l.split() for l in open(p, errors="replace")) if len(f) > 5)
    rec, errs = False, []
    for l in open(d + "/pg-round.log", errors="replace"):
        if not re.match(r"\d{4}-\d\d-\d\d \d\d:\d\d:\d\d\.\d{3}", l): continue
        t = ts(l[:23])
        if "database system was" in l or "starting PostgreSQL" in l: rec = True
        elif "database system is ready to accept" in l: rec = False
        elif "Input/output error" in l and "PANIC" not in l: errs.append(t)
        elif 'PANIC:  could not fsync file "base' in l:
            i = bisect.bisect(commits, t)
            ago = t - commits[i - 1] if i else -1
            kind = "in a recovery" if rec else "commit within 0.1 s" if ago < .1 else "commit within 1 s" if ago < 1 else "no commit for over 1 s"
            c[kind] += 1
            print(f"{d.split('/')[-2]} {d.split('/')[-1][:12]} {l[11:23]} {kind}; last commit {ago:.2f} s before; EIO errors in the 0.1 s before {sum(t - .1 <= e <= t for e in errs)}")
print(dict(c))
