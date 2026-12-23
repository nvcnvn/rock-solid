#!/usr/bin/env python3
"""acct.py ROUNDDIR DELTAS MISSING: the block each missing account's last version was written to, and what the log did to it."""
import collections, re, sys
rd, dl, ms = sys.argv[1:4]
miss = {int(l) for l in open(ms)}
last = {}
for l in open(dl):
    f = l.split("\t"); x, aid = int(f[0]), int(f[3])
    if aid in miss: last[aid] = max(last.get(aid, 0), x)
print(f"{len(miss)} missing accounts, {len(last)} of them changed by a committed transaction, transactions {min(last.values())}..{max(last.values())}")
xs = {x: a for a, x in last.items()}
recs = collections.defaultdict(list); cps = []; com = {}; at = collections.defaultdict(list)
for l in open(rd + "/waldump.txt"):
    m = re.search(r"tx:\s*(\d+), lsn: (\S+),.*?desc: (\S+)", l)
    if not m: continue
    x = int(m[1]); lsn = m[2]; v = (int(lsn.split("/")[0], 16) << 32) + int(lsn.split("/")[1], 16)
    if m[3].startswith("CHECKPOINT_"): cps.append((v, f"{lsn} checkpoint record, redo {re.search('redo ([0-9A-F/]+)', l)[1]}"))
    if m[3] == "COMMIT": com[x] = re.search(r"COMMIT \S+ (\S+)", l)[1]
    if "rel 1663/5/16396 blk" in l:
        b = re.search(r"blkref #0: rel 1663/5/16396 blk (\d+)( \(?FPW)?", l)
        if not b: continue
        o = re.search(r"new_xmax: \d+|new off: (\d+)|new_off: (\d+)", l); n = re.search(r"new[_ ]off: (\d+)", l)
        recs[int(b[1])].append((v, x, f"{lsn} {m[3]} new item {n[1] if n else '-'} tx {x}{' FULL IMAGE' if b[2] else ''}"))
        if x in xs and "UPDATE" in m[3]: at[int(b[1])].append((v, x))
for b, l in sorted(at.items()):
    print(f"\npgbench_accounts 1663/5/16396 blk {b}: {len(l)} rows, committed {com.get(l[0][1])}..{com.get(l[-1][1])}")
    mine = {x for _, x in l}; ev = list(cps)
    for v, x, s in recs[b]:
        if v == l[0][0] or v == l[-1][0] or "INIT" in s or "IMAGE" in s: ev.append((v, s))
    ev.sort(); near = [e for e in ev if e[0] >= l[0][0] - (1 << 20)]
    for v, s in near[:7]: print("   ", s)
