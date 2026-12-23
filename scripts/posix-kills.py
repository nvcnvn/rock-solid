#!/usr/bin/env python3
"""posix-kills.py: the checks of scripts/posix-kills.sh.

  calls short|lapse OUT...   read fsstress -v outputs and fail on a call a restart must not fail. Each process works in
                             a directory of its own on names it never uses twice, so no create finds its name taken, no
                             call on a file it holds finds it missing, and none loses its connection. EIO is owed only
                             by a call on file data, whose writes a kill lost; past the lease (lapse) any call may take
                             it, and what a process then holds is unknown to it, so a missing file is let pass after one.
  commits CHECK DIR          read check.sql's output and pgbench's logs (seen.<run>.*, in DIR) and fail on a
                             transaction pgbench saw commit that the table lacks or holds twice, on one no client can
                             have sent, on one whose history row is gone, and on balances that do not add up
  trace KEPT BINDIR          print which rows of the two tables that only grow are gone from their pages, and what
                             PostgreSQL's log says took each, from what a failed round left in KEPT
  late FILE OTHER S PIDFILE EXPLAIN LOG  cases of a file whose write a crash lost, nobody told yet, each printed as pass
                             or fail, failing too when no crash lost one. Opened after the crash, the first descriptor
                             still open: an fsync does not return 0 (late-fsync); a write with O_DSYNC that returns has
                             its block in OTHER, the file on another node, after a second crash (late-dsync); lseek to
                             the end does not give the size from before a lost write that extended the file (late-size); and
                             an fsync that reports the loss leaves another open descriptor failing its reads (late-held).
                             And `cat` fails with EIO until the command that EXPLAIN (explain mount) and the daemon's
                             LOG name for the file has printed that error, then works, with the writer gone (late-read)
                             and there (late-read-open). It kills the daemon of PIDFILE, making S.killed<n> and waiting
                             for S.go<n>
  --selftest                 the checks fail on what they are for, and trace finds what took a row
"""
import bisect, collections, errno, glob, os, re, signal, struct, subprocess, sys, tempfile, time

MAKES = {"creat", "mkdir", "mknod", "symlink", "link"}
NAMES = MAKES | {"unlink", "rmdir", "rename", "stat", "readlink", "getdents", "chown"}
# Linux's numbers, whatever machine reads the logs.
GONE = {107: "ENOTCONN", 103: "ECONNABORTED", 116: "ESTALE"}
LINE = re.compile(r"(\d+)/(\d+): (\w+)(?:\([^)]*\))? (?!- )(.*?)( -?\d+)?( -?\d+)$")


def name(e):
    return GONE.get(e) or errno.errorcode.get(e, str(e))


def calls(away, outs):
    bad, seen, total = [], collections.Counter(), 0
    for out in outs:
        unsure = set()
        for line in open(out, errors="replace"):
            m = LINE.match(line)
            if not m or "id=" in line:
                continue
            proc, op = m[1], m[3]
            # creat prints its open's errno, then that of an ioctl.
            e = int(m[5] if op == "creat" else m[6])
            total += 1
            if e == 0:
                continue
            seen[op, e] += 1
            if e == errno.EIO and op in NAMES:
                unsure.add(proc)
                if away == "lapse":
                    continue
            elif e == errno.ENOENT and proc not in unsure or e == errno.EEXIST and op in MAKES or e in GONE:
                pass
            else:
                continue
            bad.append(f"{os.path.basename(out)}: {name(e)}: {line.strip()[:300]}")
    print(f"   {total} calls; failed: " + (", ".join(f"{op} {name(e)} {n}" for (op, e), n in sorted(seen.items())) or "none"))
    if not total:
        bad.append("fsstress printed no call")
    for b in bad[:20]:
        print("   " + b)
    return len(bad)


def trace(kept, bindir):
    """Prints every row a committed transaction's record inserted that its place on the page no longer holds, a line for
    each page and what took it: the first later record that sets the whole page without the row."""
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
    for line in subprocess.run(dump, capture_output=True, text=True).stdout.splitlines():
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

    def at(lsn):
        """The time of the first commit after lsn, or of the last there is."""
        return times[min(bisect.bisect(times, (lsn, "")), len(times) - 1)][1][:12] if times else "?"

    images = {}

    def image(node, blk, lsn):
        if (node, blk) not in images:
            images[node, blk] = {}
            with tempfile.TemporaryDirectory() as d:
                path = rels[node][1].split("/")
                subprocess.run([*dump, "-R", f"1663/{path[1]}/{node}", "-B", str(blk), f"--save-fullpage={d}/i"], capture_output=True)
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
    return {(name, blk, what): len(rows) for (name, blk, what, _), rows in lost.items()}


def commits(check, logs):
    rows, history, sums = collections.Counter(), set(), None
    for line in open(check):
        f = line.split()
        if f[:1] == ["seen"]:
            rows[tuple(map(int, f[1:]))] += 1
        elif f[:1] == ["history"]:
            history.add(tuple(map(int, f[1:])))
        elif f[:1] == ["sums"]:
            sums = f[1:]
    acked = collections.Counter()
    for p in glob.glob(os.path.join(logs, "seen.*")):
        run = int(os.path.basename(p).split(".")[1])
        for line in open(p):
            f = line.split()
            acked[run, int(f[0])] += 1
    lost = [(r, c, s) for (r, c), n in acked.items() for s in range(1, n + 1) if (r, c, s) not in rows]
    twice = [k for k, n in rows.items() if n > 1]
    # A client's last transaction may have committed with its answer lost.
    extra = [k for k in rows if k[2] > acked[k[:2]] + 1]
    gone = sorted(k for k in rows if k not in history)
    n = sum(acked.values())
    print(f"   {n} transactions seen to commit, {len(lost)} lost, {sum(k in history for k in lost)} of them with a row in the history, {len(rows) - n + len(lost)} committed unseen, {len(twice)} twice; balances {sums}")
    for what, l in ("lost", lost), ("twice", twice), ("never sent", extra), ("committed, its history row gone", gone):
        if l:
            print(f"   {len(l)} {what} (run, client, number): {sorted(l)[:10]}")
    if not n:
        print("   pgbench saw no transaction commit")
    return len(lost) + len(twice) + len(extra) + len(gone) + (sums is None or len(set(sums)) != 1) + (not n)


def late(path, other, s, pidfile, explain, log):
    old, new, n = b"o" * 8192, b"n" * 8192, 0

    def kill():
        nonlocal n
        n += 1
        os.kill(int(open(pidfile).read()), signal.SIGKILL)
        open(f"{s}.killed{n}", "w").close()
        while not os.path.exists(f"{s}.go{n}"):
            time.sleep(0.05)

    def said(call, *args):
        try:
            call(*args)
        except OSError as e:
            return name(e.errno)
        return "0"

    def there(f, block):
        fd = os.open(other + f, os.O_RDONLY)
        os.posix_fadvise(fd, 0, 0, os.POSIX_FADV_DONTNEED)
        got = os.pread(fd, 8192, block * 8192)
        os.close(fd)
        return got == new

    def lose(case, block=0):
        """Returns a file whose acknowledged write of block a crash lost and the descriptor it was written through. The daemon
        buffers a write only while the node holds room granted to it, which the writes before it ask for."""
        for i in range(5):
            f = f".{case}{i}"
            fd = os.open(path + f, os.O_RDWR | os.O_CREAT, 0o644)
            for _ in range(40):
                os.pwrite(fd, old * 2, 0)
                time.sleep(0.05)
            os.fsync(fd)
            os.pwrite(fd, new, block * 8192)
            kill()
            if not there(f, block):
                return f, fd
            os.close(fd)
        return None, None

    def show(case, ok, text):
        print(f"{'pass' if ok else 'fail'} {case} {text}", flush=True)

    case = "late-fsync"
    f, fd = lose(case)
    if f:
        got = said(os.fsync, os.open(path + f, os.O_RDWR))
        show(case, got != "0" or there(f, 0), f"a write is lost; fsync through a descriptor opened after the crash: {got}; through the one that wrote: {said(os.fsync, fd)}")
    else:
        show(case, False, "no crash lost a write, so it shows nothing")
    case = "late-dsync"
    f, fd = lose(case)
    if f:
        got = said(os.pwrite, os.open(path + f, os.O_RDWR | os.O_DSYNC), new, 8192)
        kill()
        ok = there(f, 1)
        show(case, ok or got != "0", f"a write is lost; the next one, with O_DSYNC: {got}; after a second crash it is {'there' if ok else 'lost'} on the other node")
    else:
        show(case, False, "no crash lost a write, so it shows nothing")
    case = "late-size"
    f, fd = lose(case, 2)
    if f:
        def size(call):
            try:
                return str(call(os.open(path + f, os.O_RDWR)))
            except OSError as e:
                return name(e.errno)
        end = size(lambda new: os.lseek(new, 0, os.SEEK_END))
        show(case, end != "16384", f"a write that made the file 24576 bytes is lost; opened after the crash, lseek to its end: {end}; fstat, not judged, as an open sends the same request: {size(lambda new: os.fstat(new).st_size)}")
    else:
        show(case, False, "no crash lost a write, so it shows nothing")
    case = "late-held"
    f, fd = lose(case)
    if f:
        held, tells = os.open(path + f, os.O_RDWR), os.open(path + f, os.O_RDWR)
        told, got = said(os.fsync, tells), said(os.pread, held, 8192, 0)
        show(case, "0" not in (told, got), f"a write is lost; of two descriptors opened after the crash, an fsync through one: {told}; then a read through the other: {'the old bytes' if got == '0' else got}")
    else:
        show(case, False, "no crash lost a write, so it shows nothing")
    for case in "late-read", "late-read-open":
        f, fd = lose(case)
        if not f:
            show(case, False, "no crash lost a write, so it shows nothing")
            continue
        if case == "late-read":
            said(os.close, fd)
        cat = lambda: subprocess.run(["cat", path + f], capture_output=True, text=True)
        first, repair = cat(), None
        for _ in range(30 if first.returncode else 1):
            out = subprocess.run(explain, shell=True, capture_output=True, text=True).stdout
            repair = re.search(rf"find \S+ -xdev -inum {os.stat(path + f).st_ino} -exec [^{{]*{{}} ';'", out)
            if repair:
                break
            time.sleep(1)
        logged = repair and any("lost writes no fsync has reported" in l and repair[0] in l for l in open(log, errors="replace"))
        told = subprocess.run(repair[0], shell=True, capture_output=True, text=True).stderr.strip() if repair else "none in explain mount"
        then = cat()
        show(case, "Input/output error" in first.stderr and "Input/output error" in told and not then.returncode and logged,
             f"a write is lost; cat: {first.stderr.strip() or 'no error'}; the command{'' if logged else ', which the log does not name'}: {told or 'no error'}; cat after it: {then.stderr.strip() or 'no error'}")


def selftest():
    with tempfile.TemporaryDirectory() as d:
        def out(*lines):
            with open(f"{d}/out", "w") as f:
                f.write("".join(l + "\n" for l in lines))
            return [f"{d}/out"]
        good = ["0/1: creat f0 x:0 0 0", "0/1: creat add id=0,parent=-1", "0/2: unlink - no file", "1/4: rename(EXCHANGE) d1/f2 to f3 0", "0/3: fsync f0 5"]
        for away, lines, want in [
            ("short", good, 0), ("short", ["io_uring isn't supported by kernel"], 1),
            ("lapse", good + ["0/5: creat f1 x:0 17 0"], 1), ("short", good + ["0/5: mkdir d1 17"], 1), ("short", good + ["0/5: rename(NOREPLACE) f0 to d1/f2 2"], 1),
            ("short", good + ["0/5: unlink f0 5"], 1), ("lapse", good + ["0/5: unlink f0 5", "0/6: unlink f0 2"], 0),
            ("lapse", good + ["1/5: unlink f0 5", "0/6: unlink f0 2"], 1), ("lapse", good + ["0/5: write f0 [1,2] 107"], 1),
        ]:
            got = calls(away, out(*lines))
            assert got == want, (away, lines, got)
        os.mkdir(f"{d}/seen")
        with open(f"{d}/seen/seen.1.77", "w") as f:
            f.write("0 1 900 0 1 1\n0 2 900 0 1 2\n3 1 900 0 1 1\n")
        rows = ["sums 5 5 5 5", "seen 1 0 1", "seen 1 0 2", "seen 1 3 1", "seen 1 3 2"]
        rows += [r.replace("seen", "history") for r in rows[1:]]
        for lines, want in [(rows, 0), (rows[:2] + rows[3:], 1), (rows[:-1], 1), (rows + ["seen 1 0 1"], 1), (rows + ["seen 1 0 4", "history 1 0 4"], 1), (["sums 5 5 4 5"] + rows[1:], 1), (rows[1:], 1)]:
            got = commits(out(*lines)[0], f"{d}/seen")
            assert got == want, (lines, got)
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
        got = trace(d, f"{d}/bin")
        assert got == {("seen", 0, "an image of the page as it was before"): 1, ("seen", 1, "an insert that starts the page afresh"): 1}, got
    print("posix-kills: selftest ok")


if __name__ == "__main__":
    cmd, args = sys.argv[1], sys.argv[2:]
    if cmd == "--selftest":
        selftest()
    else:
        sys.exit(bool({"calls": lambda: calls(args[0], args[1:]), "commits": lambda: commits(*args), "trace": lambda: trace(*args) and None, "late": lambda: late(*args)}[cmd]()))
