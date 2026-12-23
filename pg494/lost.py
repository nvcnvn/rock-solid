#!/usr/bin/env python3
"""lost.py ROUNDDIR DATADIR: each table block with lost rows: the rows' records, every record of the block from there on that
is an image, a re-initialisation or starts a run of inserts at a lower offset, the checkpoints between, and the page now."""
import bisect, collections, glob, os, re, struct, sys, datetime
rd, data = sys.argv[1:3]
P = lambda s: (int(s.split("/")[0], 16) << 32) + int(s.split("/")[1], 16)
fmt = lambda x: f"{x>>32:X}/{x&0xffffffff:X}"
T = lambda t: datetime.datetime.fromtimestamp(t, datetime.timezone.utc).strftime("%T.%f")[:12]
seen, hist, files = set(), set(), {}
for l in open(rd + "/pg-check.out"):
    f = l.split()
    if f[0] == "seen": seen.add(tuple(map(int, f[1:])))
    elif f[0] == "history": hist.add(tuple(map(int, f[1:])))
    elif f[0] == "file": files[f[1]] = f[2]
when, n = {}, collections.Counter()
for p in glob.glob(rd + "/seen/seen.*"):
    r = int(os.path.basename(p).split(".")[1])
    for l in open(p):
        f = l.split()
        if len(f) >= 6: n[r, int(f[0])] += 1; when[r, int(f[0]), n[r, int(f[0])]] = int(f[4]) + int(f[5]) / 1e6
rels = {t: "1663/" + files[t][5:] for t in files}
by = collections.defaultdict(list); tx = collections.defaultdict(dict); cps = []; commit = {}; lsns = []; lines = []
inv = {v: k for k, v in rels.items()}
for l in open(rd + "/waldump.txt"):
    m = re.search(r"tx:\s*(\d+), lsn: (\S+),.*?desc: (\S+)(.*)", l)
    if not m: continue
    a, x, d = P(m[2]), int(m[1]), m[3]; lsns.append(a)
    if d.startswith("CHECKPOINT_"): cps.append((a, P(re.search(r"redo ([0-9A-F/]+)", l)[1]), d))
    if d == "COMMIT": commit[x] = (a, re.search(r"COMMIT \S+ (\S+)", l)[1])
    for r in re.finditer(r"rel (\S+) blk (\d+)( \(?FPW)?", l):
        if r[1] in inv:
            t = inv[r[1]]; o = re.search(r"off: (\d+)", m[4]); by[t, int(r[2])].append((a, x, d, int(o[1]) if o else None, bool(r[3])))
            if d.startswith("INSERT") and "off: " in l and "_LEAF" not in d: tx[x][t] = (a, int(r[2]), int(o[1]))
blob = {}
occ = {}
for s in sorted(glob.glob(rd + "/wal/0*")):
    b = os.path.basename(s)
    if not re.fullmatch(r"[0-9A-F]{24}", b): continue
    base = (int(b[8:16], 16) << 32) + (int(b[16:], 16) << 24)
    for m in re.finditer(rb"(?=/(\d+)/(\d+)/(\d+) )", open(s, "rb").read()):
        k = tuple(int(m[i]) for i in (1, 2, 3)); a = lsns[bisect.bisect_right(lsns, base + m.start()) - 1]
        occ.setdefault(k, []).append(a)
a2x = {}
for x, d in tx.items():
    if "pgbench_history" in d: a2x[d["pgbench_history"][0]] = x
k2x = {}
for k, l in occ.items():
    for a in l:
        if a in a2x: k2x[k] = a2x[a]; break
lost = collections.defaultdict(list); none = []
for t, ks in ("pgbench_history", (seen | set(when)) - hist), ("seen", (hist | set(when)) - seen):
    for k in ks:
        x = k2x.get(k)
        if x is None or t not in tx[x]: none.append((t, k)); continue
        lost[t, tx[x][t][1]].append((tx[x][t][0], tx[x][t][2], k, x))
print(f"{sum(map(len, lost.values()))} lost rows on {len(lost)} blocks; {len(none)} not found in the log {none[:8]}")
for (t, b), rs in sorted(lost.items()):
    rs.sort(); f, l = rs[0][0], rs[-1][0]; acks = [when[r[2]] for r in rs if r[2] in when]
    print(f"\n{t} {rels[t]} blk {b}: {len(rs)} rows, items {min(r[1] for r in rs)}..{max(r[1] for r in rs)}, records {fmt(f)}..{fmt(l)}, committed {commit.get(rs[0][3], (0,'?'))[1]}..{commit.get(rs[-1][3], (0,'?'))[1]}, first {rs[0][2]} last {rs[-1][2]}")
    ev = [(a, f"checkpoint record, redo {fmt(r)} ({d})") for a, r, d in cps]
    prev = None; run = 0
    for a, x, d, o, fp in by[t, b]:
        jump = o is not None and prev is not None and o <= prev
        if a >= f - (1 << 22) and (fp or "INIT" in d or jump or a == f or a == l): ev.append((a, f"{d} item {o} tx {x}{' FULL IMAGE' if fp else ''}{' <-- item number not past the last one' if jump else ''}"))
        if o is not None: prev = o
    ev.sort()
    near = [e for e in ev if e[0] >= f]
    pre = [e for e in ev if e[0] < f][-2:]
    for a, s in pre + near[:14]: print(f"    {fmt(a)} {s}")
    pth = data + "/" + files[t]
    with open(pth, "rb") as fh:
        fh.seek(b * 8192); d = fh.read(8192)
    if len(d) == 8192:
        hi, lo, _, _, lower, upper = struct.unpack("<IIHHHH", d[:16]); print(f"    the page now: lsn {fmt((hi<<32)+lo)}, {(lower-24)//4} items")
    else: print("    the page now: past the end of the file")
