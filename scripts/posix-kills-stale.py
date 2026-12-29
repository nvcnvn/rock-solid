#!/usr/bin/env python3
"""posix-kills-stale.py DIR WAL BINDIR: the pages of `seen` that PostgreSQL itself filled with another table's rows, from
what a round of scripts/posix-kills.sh left in DIR and the round's log segments in WAL. BINDIR holds pg_waldump, of
version 16 or later. It prints `stale seen BLOCK` for each and `stray RUN CLIENT NUMBER` for each foreign row of one,
read as a row of `seen`; posix-kills.py excuses those alone. --selftest: it takes no other page for one.

PostgreSQL keeps the buffer of a block whose read failed, with the page it held before. When the file has become shorter,
as after a crash that lost its last writes, the next extension takes that buffer for the new block without clearing it
(ExtendBufferedRelShared, versions 16 to 19). A page our client put in the wrong place could lead to the same line in the
log, so a page is one of these only if, in one life of the server:
  - a crash lost writes, then a read of the block failed with EIO, then the block "should be empty but is not";
  - no page of the round failed PostgreSQL's check of its checksum, as a read of a misplaced one does;
  - the block's first record after that line holds the whole page, and its bytes were never on a disk: each write computes
    the checksum in a copy, so a page still with the checksum of an older version of itself, or with none, is memory's.
"""
import contextlib, glob, io, os, re, struct, subprocess, sys, tempfile

PAGE = 8192
STAMP = r"^(\d{4}-\d\d-\d\d \d\d:\d\d:\d\d\.\d{3}) UTC "


def head(page):
    """The page's LSN, checksum, and the ends of its items and of its free space."""
    hi, lo, checksum, _, lower, upper = struct.unpack_from("<IIHHHH", page)
    return hi << 32 | lo, checksum, lower, upper


def older(page, was):
    """Tells whether was is an earlier version of page that has the same checksum: page has its items and maybe more."""
    (lsn, checksum, lower, _), (lsn0, checksum0, lower0, upper0) = head(page), head(was)
    if checksum != checksum0 or lsn0 >= lsn or not 24 < lower0 <= lower or page[24:lower0] != was[24:lower0]:
        return False
    return sum(a != b for a, b in zip(page[upper0:], was[upper0:])) * 50 < PAGE - upper0


def rows(page, but):
    """The first three integers of each row of page, except item but."""
    for i in range((head(page)[2] - 24) // 4):
        item = struct.unpack_from("<I", page, 24 + 4 * i)[0]
        at, size = item & 0x7FFF, item >> 17
        if i + 1 != but and item >> 15 & 3 == 1 and size > 23 and at + page[at + 22] + 12 <= PAGE:
            yield struct.unpack_from("<iii", page, at + page[at + 22])


def said(log, losses, file):
    """The blocks of `seen`, in file, that log says were not empty, after a loss and an EIO as above: (block, time, redo)."""
    ready = redo = None
    failed, found = [], []
    for line in open(log, errors="replace"):
        if re.search(r"page verification failed|invalid pages? ", line):
            return []
        if m := re.search(r"redo starts at (\S+)", line):
            redo = m[1]
        m = re.match(STAMP, line)
        if not m:
            continue
        if "database system is ready to accept connections" in line:
            ready, failed = m[1], []
        elif e := re.search(r'could not read blocks? (\d+)(?:\.\.(\d+))? in file "([^"]+)": Input/output error', line):
            if e[3] == file and ready and any(ready[:19] <= t <= m[1][:19] for t in losses):
                failed.append((int(e[1]), int(e[2] or e[1])))
        elif e := re.search(r'ERROR:  page (\d+) of relation "seen" should be empty but is not', line):
            if any(a <= int(e[1]) <= b for a, b in failed):
                found.append((int(e[1]), m[1], redo))
    return found


def stale(kept, wal, bindir):
    file = next((f[2] for f in map(str.split, open(f"{kept}/pg-check.out")) if f[:2] == ["file", "seen"]), None)
    losses = []
    for log in glob.glob(f"{kept}/node-*.log"):
        for line in open(log, errors="replace"):
            if m := re.match(r"(\S+ \S+) .* adopted at .*, open files whose writes the crash lost: [1-9]", line):
                losses.append(m[1].replace("/", "-"))
    first = min((f for f in os.listdir(wal) if re.fullmatch("[0-9A-F]{24}", f)), default=None)
    out = {}
    for block, when, redo in said(f"{kept}/pg-round.log", losses, file) if file and first else []:
        start = redo or f"{first[8:16]}/{first[22:]}000000"
        with tempfile.TemporaryDirectory() as d:
            # It ends at the end of the log with an error, always.
            dump = subprocess.run([f"{bindir}/pg_waldump", "-p", wal, "-s", start, f"--save-fullpage={d}/i"], capture_output=True, text=True, env={**os.environ, "TZ": "UTC"}).stdout
            mine, record = f"/{file.split('/')[-1]} blk {block}", None
            for line in dump.splitlines():
                m = re.match(r"rmgr: (\S+)\s.*?lsn: (\w+)/(\w+), prev \S+, desc: (.*)", line)
                if not m:
                    continue
                if t := m[1] == "Transaction" and re.match(r"(?:COMMIT|ABORT) (\S+ \S+) UTC", m[4]):
                    # A record is no older than the line when the next transaction to end is not.
                    if record and t[1] >= when:
                        break
                    record = None
                elif not record and re.search(re.escape(mine) + r"\b", m[4]):
                    record = int(m[2], 16) << 32 | int(m[3], 16), m[4]
            else:
                record = None
            if not record:
                continue
            pages = {}
            for f in glob.glob(f"{d}/i/*_main"):
                hi, lo, rel = re.search(r"([0-9A-F]{8})-([0-9A-F]{8})\.(\d+\.\d+\.\d+\.\d+)_main$", f).groups()
                pages[int(hi, 16) << 32 | int(lo, 16), rel] = f
            node = f".{file.split('/')[-1]}.{block}"
            page = next((open(f, "rb").read() for (lsn, rel), f in pages.items() if lsn == record[0] and rel.endswith(node)), None)
            if page is None or head(page)[0] == 0:
                continue
            if head(page)[1] and not any(older(page, open(f, "rb").read()) for (lsn, rel), f in pages.items() if lsn < record[0] and not rel.endswith(node)):
                continue
            off = re.match(r"INSERT off:? (\d+)", record[1])
            out[block] = sorted(rows(page, int(off[1]) if off else 0))
    for block, strays in sorted(out.items()):
        print(f"stale seen {block}")
        for r in strays:
            print("stray", *r)
    return out


def selftest():
    checks = os.path.join(os.path.dirname(os.path.abspath(__file__)), "posix-kills.py")

    def page(lsn, checksum, *rows):
        """A page of rows of 40 bytes, the last at the start."""
        items = b"".join(struct.pack("<I", PAGE - 40 * (i + 1) | 1 << 15 | 40 << 17) for i in range(len(rows)))
        data = b"".join(struct.pack("<22xBxiii4x", 24, *r) for r in reversed(rows))
        top = struct.pack("<IIHHHHHHI", 0, lsn, checksum, 0, 24 + len(items), PAGE - len(data), PAGE, PAGE | 4, 0) + items
        return top + bytes(PAGE - len(top) - len(data)) + data

    accounts = [(500 + i, 6, 0) for i in range(20)]
    seen = [(1, 0, 1), (1, 0, 2), (1, 0, 3)]
    ready = "2026-01-01 10:00:00.000 UTC [1] LOG:  database system is ready to accept connections\n"
    eio = '2026-01-01 10:00:02.000 UTC [2] ERROR:  could not read blocks 7..7 in file "base/5/9": Input/output error\n'
    line = '2026-01-01 10:00:04.100 UTC [3] ERROR:  page 7 of relation "seen" should be empty but is not\n'
    lost = "2026/01/01 10:00:01 volume 1 adopted at /m, session 2 incarnation 3, resent requests: 0, open files whose writes the crash lost: 2\n"
    heap = 'heap table "postgres.public.seen", block {}, offset 1:\n    number of attributes 4 exceeds maximum expected for table 3\n'.format
    index = 'btree index "postgres.public.seen_pkey":\n    ERROR:  heap tuple ({},1) from table "seen" lacks matching index tuple within index "seen_pkey"\n'.format
    rec = "rmgr: {:<11} len (rec/tot):     54/    54, tx: {:>10}, lsn: 0/{:08X}, prev 0/01000000, desc: {}\n".format
    good = {"log": ready + eio + line, "node": lost, "image": page(0x1000180, 77, *accounts, seen[2]), "source": page(0x1000050, 77, *accounts),
            "table": seen + accounts, "amcheck": index(7) + heap(7), "record": "INSERT off: 21, flags: 0x00"}

    def excused(**change):
        """What is found of the round good with change, and whether each check then passes."""
        c = {**good, **change}
        with tempfile.TemporaryDirectory() as d:
            for sub in "wal", "bin", "images", "seen":
                os.mkdir(f"{d}/{sub}")
            for name, text in {
                "pg-round.log": c["log"], "node-12.log": c["node"], "wal/000000010000000000000001": "", "amcheck.out": c["amcheck"], "seen/seen.1.77": "0 1 9 0 1 1\n" * 3,
                "pg-check.out": "file seen base/5/9\nsums 5 5 5 5\n" + "".join("seen %d %d %d\n" % r for r in c["table"]) + "".join("history %d %d %d\n" % r for r in seen),
                "bin/pg_waldump": '#!/bin/sh\nfor a; do case $a in --save-fullpage=*) cp -r "${0%/bin/*}/images" "${a#*=}" ;; esac; done\ncat <<END\n' + "".join([
                    rec("Heap", 5, 0x1000100, "LOCK xmax: 5, off: 3, blkref #0: rel 1663/5/8 blk 3 FPW"),
                    rec("Transaction", 5, 0x1000180, "COMMIT 2026-01-01 10:00:01.500000 UTC"),
                    rec("Heap", 6, 0x1000200, f"{c['record']}, blkref #0: rel 1663/5/9 blk 7 FPW"),
                    rec("Transaction", 6, 0x1000300, "COMMIT 2026-01-01 10:00:04.200000 UTC")]) + "END\n"}.items():
                with open(f"{d}/{name}", "w") as f:
                    f.write(text)
            os.chmod(f"{d}/bin/pg_waldump", 0o755)
            for name, p in ("01000100.1663.5.8.3", c["source"]), ("01000200.1663.5.9.7", c["image"]):
                with open(f"{d}/images/00000001-00000000-{name}_main", "wb") as f:
                    f.write(p)
            with open(f"{d}/pg-stale.out", "w") as f, contextlib.redirect_stdout(f):
                found = stale(d, f"{d}/wal", f"{d}/bin")
            run = lambda *a: subprocess.run([sys.executable, checks, *a, f"{d}/pg-stale.out"], capture_output=True).returncode
            return sorted(found), run("commits", f"{d}/pg-check.out", f"{d}/seen", "3") == 0, run("amcheck", f"{d}/amcheck.out") == 0

    for what, change, want in [
        ("the case itself", {}, ([7], True, True)),
        ("a page never on a disk, so with no checksum", {"image": page(0x1000180, 0, *accounts, seen[2])}, ([7], True, True)),
        ("a row gone too", {"table": seen[1:] + accounts}, ([7], False, True)),
        ("a foreign row of no such page", {"table": seen + accounts + [(900, 6, 0)]}, ([7], False, True)),
        ("a row twice", {"table": seen + accounts + seen[:1]}, ([7], False, True)),
        ("damage to another page", {"amcheck": index(7) + heap(7) + heap(8)}, ([7], True, False)),
        ("an index without a row of another page", {"amcheck": index(8)}, ([7], True, False)),
        ("damage with no place", {"amcheck": heap(7) + 'btree index "postgres.public.seen_pkey":\n    ERROR:  item order invariant violated\n'}, ([7], True, False)),
        ("pg_amcheck that only failed", {"amcheck": "pg_amcheck: error: connection failed\n"}, ([7], True, False)),
        ("pg_amcheck that said nothing", {"amcheck": ""}, ([7], True, False)),
        ("no line", {"log": ready + eio}, ([], False, False)),
        ("no EIO", {"log": ready + line}, ([], False, False)),
        ("an EIO of another file", {"log": ready + eio.replace("5/9", "5/8") + line}, ([], False, False)),
        ("an EIO before a restart", {"log": ready + eio + ready.replace("00.000", "03.000") + line}, ([], False, False)),
        ("no writes lost", {"node": lost.replace("lost: 2", "lost: 0")}, ([], False, False)),
        ("a misplaced page read", {"log": ready + eio + "2026-01-01 10:00:03.000 UTC [2] LOG:  page verification failed, calculated checksum 5 but expected 6\n" + line}, ([], False, False)),
        ("a misplaced page, its checksum its own", {"image": page(0x1000180, 78, *accounts, seen[2])}, ([], False, False)),
        ("a checksum another page has by chance", {"source": page(0x1000050, 77, *[(i, i, i) for i in range(20)])}, ([], False, False)),
        ("the source as its image is, so as it was on disk", {"source": page(0x1000180, 77, *accounts)}, ([], False, False)),
        ("a record before the line", {"log": ready + eio + line.replace("04.100", "05.000")}, ([], False, False)),
    ]:
        got = excused(**change)
        assert got == want, (what, got, want)
    print("posix-kills-stale: selftest ok")


if __name__ == "__main__":
    selftest() if sys.argv[1:] == ["--selftest"] else stale(*sys.argv[1:])
