#!/usr/bin/env python3
"""recov.py LOGSDIR...: every crash recovery that ended the postmaster: when it began, the kills of the daemon since then,
the error that ended it. One with no kill since it began failed by a loss its own first syncs did not report."""
import collections, re, sys
c = collections.Counter()
for d in sys.argv[1:]:
    kills = [l[11:23] for l in open(d + "/kills.log") if "is killed" in l]
    begin = sync = err = ""
    from_ = min((l[11:23] for l in open(d + "/pg-round.log") if re.match(r"\d{4}-", l)), default="")
    for l in open(d + "/pg-round.log", errors="replace"):
        if not re.match(r"\d{4}-\d\d-\d\d ", l): continue
        t = l[11:23]
        if re.search("database system was (interrupted|not properly)|database system shutdown was interrupted|starting PostgreSQL|all server processes terminated", l) and "not properly" not in l: begin = t; sync = ""
        elif "not properly shut down" in l: sync = t
        elif re.search(r"FATAL:|PANIC:", l) and "Input/output" in l: err = l[24:].split("] ", 1)[-1].strip()
        elif re.search("shutting down due to startup process failure|aborting startup", l):
            ks = [k for k in kills if begin <= k <= t]
            after = [k for k in ks if sync and k >= sync]
            kind = "a kill after its first syncs" if after else "a kill during them" if ks else "NO KILL since it began"
            c[kind] += 1
            print(f"{d.split('/')[-2]} {d.split('/')[-1][:14]} began {begin} synced {sync or '-'} ended {t}; kills {' '.join(ks) or 'none'}; {kind}; {re.sub('[0-9]+ in file', 'N in file', err)[:90]}")
print(dict(c))
