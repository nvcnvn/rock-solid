#!/usr/bin/env python3
"""posix-kills-trace.py KEPT BINDIR: which rows of the two tables that only grow are gone from their pages, and what
PostgreSQL's log says took each, from what a failed round of scripts/posix-kills.sh left in KEPT. BINDIR holds
pg_waldump, whose images of whole pages need version 16. It judges nothing. --selftest: it finds what took a row.
"""
import bisect, collections, contextlib, glob, io, os, re, struct, subprocess, sys, tempfile


def trace(kept, bindir):
    """Prints every row a committed transaction's record inserted that its place on the page no longer holds, a line for
    each page and what took it: the first later record that sets the whole page without the row."""
    if not os.path.exists(f"{kept}/pg-check.out"):
        print("   no row traced: the server never came back to say which file holds which table")
        return {}
    data, wal, PAGE = f"{kept}/data", f"{kept}/wal", 8192
    rels = {f[2].split("/")[-1]: (f[1], f[2]) for f in map(str.split, open(f"{kept}/pg-check.out")) if f[:1] == ["file"] and f[1] in ("pgbench_history", "seen")}
    first = min(f for f in os.listdir(wal) if re.fullmatch("[0-9A-F]{24}", f))
    dump = [f"{bindir}/pg_waldump", "-p", wal, "-s", f"{first[8:16]}/{first[22:]}000000"]

    def num(lsn):
        hi, lo = lsn.split("/")
        return int(hi, 16) << 32 | int(lo, 16)

    def xmins(page):
        """The transaction that inserted each item of a heap page."""
        out = {}
        for i in range(max(0, (struct.unpack_from("<H", page, 12)[0] - 24) // 4)):
            item = struct.unpack_from("<I", page, 24 + 4 * i)[0]
            if item >> 15 & 3 == 1:
                out[i + 1] = struct.unpack_from("<I", page, item & 0x7FFF)[0]
        return out

    commits, records, checkpoints, times = set(), collections.defaultdict(list), [], []
    # It ends at the end of the log with an error, always.
    log = subprocess.run(dump, capture_output=True, text=True)
    for line in log.stdout.splitlines():
        m = re.match(r"rmgr: (\S+)\s+len.*?tx:\s+(\d+), lsn: (\S+), prev \S+, desc: (.*)", line)
        if not m:
            continue
        tx, lsn, desc = int(m[2]), num(m[3]), m[4]
        if m[1] == "Transaction" and desc.startswith("COMMIT"):
            commits.add(tx)
            times.append((lsn, re.search(r"\d{4}-\S+ (\S+)", desc)[1]))
        elif desc.startswith("CHECKPOINT_"):
            # Of version 17 on, CHECKPOINT_REDO marks where one starts and names no position.
            if redo := re.search(r"redo (\S+);", desc):
                checkpoints.append((num(redo[1]), lsn))
        for b in re.finditer(r"rel \S+/(\d+) (?:fork (\w+) )?blk (\d+)( FPW)?", desc):
            if b[1] in rels and b[2] in (None, "main"):
                off = re.search(r"off:? (\d+)", desc)
                records[b[1], int(b[3])].append((lsn, tx, desc.split(" ")[0], int(off[1]) if off else 0, bool(b[4]) or "FPI" in desc))

    if not records:
        print(f"   no row traced: pg_waldump printed no record of the tables: {log.stderr.strip()[-300:]}")
        return {}

    def at(lsn):
        """The time of the first commit after lsn, or of the last there is."""
        return times[min(bisect.bisect(times, (lsn, "")), len(times) - 1)][1][:12] if times else "?"

    images = {}

    def image(node, blk, lsn):
        if (node, blk) not in images:
            images[node, blk] = {}
            with tempfile.TemporaryDirectory() as d:
                path = rels[node][1].split("/")
                got = subprocess.run([*dump, "-R", f"1663/{path[1]}/{node}", "-B", str(blk), f"--save-fullpage={d}/i"], capture_output=True, text=True)
                if "option" in got.stderr:
                    print("   this pg_waldump saves no images of pages, so one that took a row is named by none: it needs version 16")
                for f in glob.glob(f"{d}/i/*"):
                    hi, lo = re.search(r"([0-9A-F]{8})-([0-9A-F]{8})\.", os.path.basename(f)).groups()
                    images[node, blk][num(f"{hi}/{lo}")] = xmins(open(f, "rb").read())
        return images[node, blk].get(lsn)

    lost = collections.defaultdict(list)
    for (node, blk), rs in records.items():
        with open(f"{data}/{rels[node][1]}", "rb") as f:
            f.seek(blk * PAGE)
            page = f.read(PAGE)
        now = xmins(page) if len(page) == PAGE else {}
        for i, (lsn, tx, op, off, _) in enumerate(rs):
            if not op.startswith("INSERT") or tx not in commits or now.get(off) == tx:
                continue
            took = what = None
            for l, _, o, _, full in rs[i + 1:]:
                if full and (got := image(node, blk, l)) is not None and got.get(off) != tx:
                    took, what = l, "an image of the page as it was before"
                    break
                if not full and o == "INSERT+INIT":
                    took, what = l, "an insert that starts the page afresh"
                    break
            if any(redo > lsn and (took is None or done < took) for redo, done in checkpoints):
                what = f"{what or 'nothing in the log'}, a checkpoint having completed since the row"
            lost[rels[node][0], blk, what or "nothing in the log", took].append((lsn, tx))
    kills = [l.split()[1] for l in open(f"{kept}/kills.log")]
    for (name, blk, what, took), rows in sorted(lost.items(), key=lambda g: g[1][0]):
        a, b, end = at(rows[0][0]), at(rows[-1][0]), at(took) if took else "-"
        print(f"   {len(rows)} rows of page {blk} of {name} are gone, committed about {a} to {b} UTC; taken by {what}, about {end}; kills since: {' '.join([k for k in kills if k >= a and (not took or k <= end)][:4]) or 'none'}")
    print(f"   {sum(map(len, lost.values()))} rows gone of {sum(tx in commits and op.startswith('INSERT') for rs in records.values() for _, tx, op, _, _ in rs)} inserted, on {len(lost)} pages")
    # Those of `seen` alone, which has one row for each transaction.
    traced = sum(len(rows) for (name, *_), rows in lost.items() if name == "seen")
    said = re.search(r"(\d+) lost", open(f"{kept}/pg-commits.out").read()) if os.path.exists(f"{kept}/pg-commits.out") else None
    if said and int(said[1]) > traced:
        print(f"   {int(said[1]) - traced} of the {said[1]} transactions lost have no record in the log: the log lost them, not a page")
    return {(name, blk, what): len(rows) for (name, blk, what, _), rows in lost.items()}


def selftest():
    with tempfile.TemporaryDirectory() as d:
        # Three rows, a page each, committed by transaction 7: transaction 8 logs the first's page without it, starts the
        # second's afresh, and leaves the third's alone.
        def page(*xids):
            head = struct.pack("<12xH10x", 24 + 4 * len(xids))
            items = b"".join(struct.pack("<I", 4096 + 32 * i | 1 << 15) for i in range(len(xids)))
            return (head + items).ljust(4096, b"\0") + b"".join(struct.pack("<I28x", x) for x in xids).ljust(4096, b"\0")
        for sub in "data/base/5", "wal", "bin", "images":
            os.makedirs(f"{d}/{sub}")
        with open(f"{d}/data/base/5/9", "wb") as f:
            f.write(page(8) + page(8) + page(7))
        open(f"{d}/wal/000000010000000000000001", "w").close()
        with open(f"{d}/images/00000001-00000000-01000500.1663.5.9.0_main", "wb") as f:
            f.write(page(8))
        with open(f"{d}/pg-check.out", "w") as f:
            f.write("file seen base/5/9\n")
        with open(f"{d}/kills.log", "w") as f:
            f.write("2026-01-01 10:00:01.000 UTC the daemon is killed\n")
        rec = "rmgr: {:<11} len (rec/tot):     54/    54, tx: {:>10}, lsn: 0/{:08X}, prev 0/01000000, desc: {}\n".format
        with open(f"{d}/bin/pg_waldump", "w") as f:
            f.write('#!/bin/sh\nfor a; do case $a in --save-fullpage=*) cp -r "${0%/bin/*}/images" "${a#*=}" ;; esac; done\ncat <<END\n')
            f.writelines([
                rec("XLOG", 0, 0x1000100, "CHECKPOINT_REDO wal_level replica"),
                *(rec("Heap", 7, 0x1000200 + b, f"INSERT+INIT off: 1, flags: 0x08, blkref #0: rel 1663/5/9 blk {b}") for b in range(3)),
                rec("Transaction", 7, 0x1000300, "COMMIT 2026-01-01 10:00:00.000000 UTC"),
                rec("Heap", 8, 0x1000500, "INSERT off: 1, flags: 0x00, blkref #0: rel 1663/5/9 blk 0 FPW"),
                rec("Heap", 8, 0x1000600, "INSERT+INIT off: 1, flags: 0x00, blkref #0: rel 1663/5/9 blk 1"),
                rec("Transaction", 8, 0x1000700, "COMMIT 2026-01-01 10:00:02.000000 UTC"),
                "END\n"])
        os.chmod(f"{d}/bin/pg_waldump", 0o755)
        with open(f"{d}/pg-commits.out", "w") as f:
            f.write("   9 transactions seen to commit, 3 lost, 0 of them\n")
        printed = io.StringIO()
        with contextlib.redirect_stdout(printed):
            got = trace(d, f"{d}/bin")
        assert "1 of the 3 transactions lost have no record in the log" in printed.getvalue(), printed.getvalue()
        assert got == {("seen", 0, "an image of the page as it was before"): 1, ("seen", 1, "an insert that starts the page afresh"): 1}, got
        os.remove(f"{d}/pg-check.out")
        assert trace(d, f"{d}/bin") == {}
    print("posix-kills-trace: selftest ok")


if __name__ == "__main__":
    selftest() if sys.argv[1:] == ["--selftest"] else trace(*sys.argv[1:])
