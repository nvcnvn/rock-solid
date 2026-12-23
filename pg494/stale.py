#!/usr/bin/env python3
"""stale.py ROUNDDIR: every full-page image in the round's log whose page LSN is not past the last earlier record that changed that block:
the page was read back as it was before a logged change."""
import collections, glob, os, re, shutil, struct, subprocess, sys
rd = sys.argv[1]; B = glob.glob("/usr/lib/postgresql/*/bin")[-1]
P = lambda s: (int(s.split("/")[0], 16) << 32) + int(s.split("/")[1], 16)
fmt = lambda x: f"{x>>32:X}/{x&0xffffffff:X}"
dump, img = rd + "/waldump.txt", rd + "/images"
if not os.path.exists(dump) or not os.path.isdir(img):
    shutil.rmtree(img, ignore_errors=True)
    subprocess.run([B + "/pg_waldump", "-p", rd + "/wal", "-s", "0/01000000", "--save-fullpage=" + img], stdout=open(dump, "w"), stderr=open(rd + "/waldump.err", "w"))
page = {}
for f in os.listdir(img):
    m = re.match(r"\w+-(\w+)-(\w+)\.(\d+)\.(\d+)\.(\d+)\.(\d+)_main", f)
    if m:
        hi, lo = struct.unpack("<II", open(f"{img}/{f}", "rb").read(8))
        page[(int(m[1], 16) << 32) + int(m[2], 16), f"{m[3]}/{m[4]}/{m[5]}", int(m[6])] = (hi << 32) + lo
last, n, end, bad, recs = {}, 0, 0, [], 0
items, again = {}, collections.OrderedDict()  # heap pages initialised again
kinds = collections.Counter()
for l in open(dump):
    m = re.search(r"tx:\s*(\d+), lsn: (\S+),.*?desc: (\S+)", l)
    if not m: continue
    a = P(m[2]); recs += 1
    for r in re.finditer(r"blkref #(\d+): rel (\S+) (fork \w+ )?blk (\d+)( \(?FPW)?", l):
        if r[3] and "main" not in r[3]: continue
        k = (r[2], int(r[4]))
        # A heap page is initialised only while it is empty: after other records of it that takes a prune or a vacuum in between.
        if r[1] == "0":
            if m[3].endswith("+INIT") and items.get(k): again.setdefault(k, []).append((a, m[1], m[3], items[k]))
            if m[3] in ("PRUNE", "VACUUM", "TRUNCATE"): items[k] = 0
            elif m[3].split("+")[0] in ("INSERT", "UPDATE", "HOT_UPDATE", "MULTI_INSERT"): items[k] = items.get(k, 0) * (not m[3].endswith("+INIT")) + 1
        pl = page.get((a, *k))
        if pl is not None:
            n += 1
            if k in last and pl <= last[k][0]: bad.append((a, m[1], m[3], k, pl, last[k]))
        # VISIBLE and hint-only references of a heap page set no LSN on it unless it is imaged.
        if m[3] == "VISIBLE" and pl is None: continue
        # Two backends may log one page's hint bits at once, both images with its earlier LSN; no change is missing.
        if m[3] == "FPI_FOR_HINT": continue
        last[k] = (a, m[1], m[3])
print(f"{rd}: {recs} records, {n} full images, {len(bad)} stale on {len({b[3] for b in bad})} blocks; log ends: {open(rd+'/waldump.err').read().strip()[-90:]}")
for a, x, d, k, pl, (la, lx, ld) in bad[:int(sys.argv[2]) if len(sys.argv) > 2 else 12]:
    print(f"   image at {fmt(a)} ({d}, tx {x}) of {k[0]} blk {k[1]}: page lsn {fmt(pl)}, though the last record before it is {fmt(la)} ({ld}, tx {lx})")
for k, l in again.items():
    for a, x, d, was in l: print(f"   {k[0]} blk {k[1]}: {d} at {fmt(a)}, tx {x}, though {was} records had filled it")
