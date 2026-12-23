#!/usr/bin/env python3
"""between.py ROUNDDIR KILLS.log: for each block stale.py reports, the last record before the damage, the damage, the kills between their
times, the checkpoint records between them, and the first checkpoint record after the damage."""
import bisect, re, subprocess, sys, os
rd, kills = sys.argv[1:3]
P = lambda s: (int(s.split("/")[0], 16) << 32) + int(s.split("/")[1], 16)
out = subprocess.run([sys.executable, os.path.join(os.path.dirname(os.path.abspath(__file__)), "stale.py"), rd, "999"], capture_output=True, text=True).stdout
hit = {}
for l in out.splitlines():
    if m := re.match(r"\s+image at (\S+) .* of (\S+) blk (\d+):", l): hit[m[2], int(m[3]), P(m[1])] = "image"
    elif m := re.match(r"\s+(\S+) blk (\d+): \S+INIT at ([^,]+),", l): hit[m[1], int(m[2]), P(m[3])] = "init"
blocks = {k[:2] for k in hit}; recs = {b: [] for b in blocks}; cps = []; times = []
for l in open(rd + "/waldump.txt"):
    m = re.search(r"lsn: (\S+),.*?desc: (\S+)", l)
    if not m: continue
    a = P(m[1])
    if m[2].startswith("CHECKPOINT_"): cps.append((a, m[2][11:]))
    elif m[2] in ("COMMIT", "ABORT"): times.append((a, re.search(r"(\d{4}-\S+ \S+) UTC", l)[1]))
    elif m[2] != "FPI_FOR_HINT" or any((*b, a) in hit for b in blocks):
        for r in re.finditer(r"rel (\S+) blk (\d+)", l):
            if (b := (r[1], int(r[2]))) in blocks: recs[b].append(a)
ks = [l[:23] for l in open(kills) if "daemon is killed" in l]
def at(a, d):
    i = bisect.bisect_left(times, (a,)); i = min(max(i + d, 0), len(times) - 1); return times[i][1]
n = bad = 0
for (rel, blk, a), how in sorted(hit.items(), key=lambda x: x[0][2]):
    before = [x for x in recs[rel, blk] if x < a][-1]
    mid = [c for c in cps if before < c[0] < a]; nxt = next((c for c in cps if c[0] > a), None)
    t0, t1 = at(before, 0), at(a, 0); k = [x[11:] for x in ks if t0 < x < t1]
    n += 1; bad += bool(mid)
    print(f"   {rel} blk {blk} {how}: last good record {t0[11:23]}, kills between {k}, damaged by {t1[11:23]}, checkpoints between {mid}, next checkpoint {nxt[1] if nxt else None}")
print(f"{os.path.basename(rd)}: {n} blocks damaged, {bad} with a checkpoint record between")
