#!/usr/bin/env python3
"""classify.py DATADIR WALDIR KILLSLOG BINDIR FROM_LSN [REL=FILENODE...]: every row a committed transaction's log record
inserted into an insert-only table that its place on the page no longer holds, and what the log says took it.

DATADIR is the data directory after the last recovery and its server's stop. For each such row, R is the first later
record that sets the whole page (a full-page image, or an insert that initialises the page) without the row:
  image   R is an image without the row, no checkpoint having begun and completed between the row's record and R:
          suspect 2, a backend changed the old page after a kill
  init    the same with an insert that initialises the page: after a kill the file was shorter and was extended again
  ckpt    a checkpoint began after the row's record and completed before R, or no R: suspect 1
  none    neither
"""
import bisect, collections, glob, os, re, struct, subprocess, sys, tempfile

data, wal, kills, bindir, start = sys.argv[1:6]
rels = dict(a.split("=") for a in sys.argv[6:])
num = lambda l: (int(l.split("/")[0], 16) << 32) | int(l.split("/")[1], 16)
PAGE = 8192


def xmins(page):
    """line pointer -> xmin of the tuples on a heap page."""
    lower = struct.unpack_from("<H", page, 12)[0]
    out = {}
    for i in range(max(0, (lower - 24) // 4)):
        lp = struct.unpack_from("<I", page, 24 + 4 * i)[0]
        off, flags = lp & 0x7FFF, lp >> 15 & 3
        if flags == 1:
            out[i + 1] = struct.unpack_from("<I", page, off)[0]
    return out


imgs = tempfile.mkdtemp()
commits, recs, ckpts, times = {}, collections.defaultdict(list), [], []
names = {v: k for k, v in rels.items()}
p = subprocess.Popen([f"{bindir}/pg_waldump", "-p", wal, "-s", start], stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, text=True)
HEAD = re.compile(r"rmgr: (\S+)\s+len.*?tx:\s+(\d+), lsn: (\S+), prev \S+, desc: (.*)")
for line in p.stdout:
    m = HEAD.match(line)
    if not m:
        continue
    rm, tx, lsn, desc = m[1], int(m[2]), num(m[3]), m[4]
    if rm == "Transaction" and desc.startswith("COMMIT"):
        commits[tx] = lsn
        times.append((lsn, re.search(r"\d{4}-\S+ (\S+)", desc)[1]))
    elif desc.startswith("CHECKPOINT_"):
        ckpts.append((num(re.search(r"redo (\S+);", desc)[1]), lsn))
    for b in re.finditer(r"rel \d+/\d+/(\d+) (?:fork (\w+) )?blk (\d+)( FPW)?", desc):
        if b[1] in names and b[2] in (None, "main"):
            off = re.search(r"off: (\d+)", desc)
            recs[b[1], int(b[3])].append((lsn, tx, desc.split(" ")[0], int(off[1]) if off else 0, bool(b[4]) or "FPI" in desc, m[3]))

killed = [l.split()[1] for l in open(kills) if "is killed" in l]


def at(lsn):
    i = bisect.bisect(times, (lsn, "z"))
    return times[max(0, i - 1)][1][:12] if times else "?"


def image(fn, blk, lsn):
    d = f"{imgs}/{fn}.{blk}"
    if not os.path.isdir(d):
        subprocess.run([f"{bindir}/pg_waldump", "-p", wal, "-s", start, "-R", f"1663/5/{fn}", "-B", str(blk), "--save-fullpage", d], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    for f in glob.glob(f"{d}/*"):
        hi, lo = [int(x, 16) for x in re.search(r"([0-9A-F]{8})-([0-9A-F]{8})\.", os.path.basename(f)).groups()]
        if (hi << 32 | lo) == lsn:
            return open(f, "rb").read()


groups = collections.defaultdict(list)
total = collections.Counter()
for (fn, blk), rs in recs.items():
    path = f"{data}/base/5/{fn}"
    with open(path, "rb") as f:
        f.seek(blk * PAGE)
        page = f.read(PAGE)
    now = xmins(page) if len(page) == PAGE else {}
    plsn = "%X/%X" % struct.unpack_from("<II", page) if len(page) == PAGE else "past the end"
    for i, (lsn, tx, op, off, _, text) in enumerate(rs):
        if not op.startswith("INSERT") or tx not in commits:
            continue
        total[names[fn]] += 1
        if now.get(off) == tx:
            continue
        r = why = None
        for l2, t2, op2, off2, fpw, text2 in rs[i + 1:]:
            if fpw:
                img = image(fn, blk, l2)
                if img is None:
                    why = "no image saved"
                    continue
                if xmins(img).get(off) != tx:
                    r, why = (l2, t2, text2), "image"
                    break
            elif op2 == "INSERT+INIT":
                r, why = (l2, t2, text2), "init"
                break
        done = [c for c in ckpts if c[0] > lsn and (r is None or c[1] < r[0])]
        kind = "ckpt" if done else (why if r else "none")
        groups[names[fn], fn, blk, kind, why, r, plsn].append((off, tx, lsn))
print("inserted by committed transactions:", dict(total))
sums = collections.Counter()
for (name, fn, blk, kind, why, r, plsn), rows in sorted(groups.items(), key=lambda g: g[1][0][2]):
    rows.sort(key=lambda x: x[2])
    sums[name, kind] += len(rows)
    a, b = at(rows[0][2]), at(rows[-1][2])
    end = at(r[0]) if r else "-"
    ks = [k[:12] for k in killed if k[:12] >= a and (not r or k[:12] <= end)]
    print(f"{kind:5} {name} blk {blk}: {len(rows)} rows off {rows[0][0]}..{rows[-1][0]} tx {rows[0][1]}..{rows[-1][1]} lsn {rows[0][2]>>32:X}/{rows[0][2]&0xffffffff:X}..{rows[-1][2]&0xffffffff:X} about {a}..{b}; "
          f"then {why} at {r[2] if r else '-'} tx {r[1] if r else '-'} about {end}; kills between: {' '.join(ks[:4]) or 'none'}; page lsn now {plsn}")
print("lost rows by kind:", {f"{n} {k}": v for (n, k), v in sorted(sums.items())})
