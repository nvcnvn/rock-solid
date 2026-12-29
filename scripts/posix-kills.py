#!/usr/bin/env python3
"""posix-kills.py: the checks of scripts/posix-kills.sh.

  calls short|lapse OUT...   read fsstress -v outputs and fail on a call a restart must not fail. Each process works in
                             a directory of its own on names it never uses twice, so no create finds its name taken, no
                             call on a file it holds finds it missing, and none loses its connection. No call may take EIO,
                             as no kill loses a write, but past the lease (lapse) any may, and what a process then holds is unknown to it, so a missing file is let pass after one.
                             No call of root on a volume with room fails with ENOSPC, EROFS or EACCES, and some writes
                             must have worked
  commits CHECK DIR MIN [STALE]   read check.sql's output and pgbench's logs (seen.<run>.*, in DIR) and fail on a
                             transaction pgbench saw commit that the table lacks or holds twice, on one no client can
                             have sent, on one whose history row is gone or there twice, on a history row of none, on
                             balances that do not add up; exit 3 on fewer than MIN transactions, which show little.
                             STALE is posix-kills-stale.py's output, whose stray rows no client sent and are not counted
  amcheck OUT STALE          fail on a line of pg_amcheck's output that is of no page of STALE
  windows LOG DIR            print how many panics of PostgreSQL's LOG at a data file's loss had a commit beside them
  late FILE OTHER S PIDFILE STORAGEPID EXPLAIN LOG CASE...
                             the CASEs of what a file operation promised, looked at in OTHER, FILE on another node, after
                             a crash, each printed as pass or fail, or void when no crash met what the case is there
                             for. It kills the daemon of PIDFILE, making S.killed<n>, not empty to ask that the
                             successor come only past the session's lease, as then it keeps no write, and waiting for S.go<n>; to have a call in flight at the kill it stops the storage node of STORAGEPID.
      late-truncate, late-rename   one that returned 0 before a crash, and one in flight at a crash that did not take
                             effect before it and returned 0 after, are done on the other node
      late-twice             a mkdir, a link, a rename, an unlink and a rmdir that the store did before the crash, unanswered,
                             and that the kernel sends again after it, return 0
      late-synced            the bytes an fsync, an fdatasync or an O_DSYNC write returned 0 for are there, while a write
                             beside them that no fsync covered is lost
      The rest open a file anew after a crash lost a write to it and nobody was told, the first descriptor still open:
      late-fsync             an fsync does not return 0
      late-dsync             a write with O_DSYNC that returns has its block on the other node after a second crash
      late-size              lseek to the end does not give the size from before a lost write that extended the file
      late-held              an fsync that reports the loss leaves another open descriptor failing its reads
      late-read, late-read-open    `cat` fails with EIO until the command that EXPLAIN (explain mount) and the daemon's LOG
                             name for the file has printed that error, then works, with the writer gone and there
  --selftest                 the checks fail on what they are for
"""
import collections, datetime, errno, glob, os, re, signal, subprocess, sys, tempfile, threading, time

MAKES = {"creat", "mkdir", "mknod", "symlink", "link"}
NAMES = MAKES | {"unlink", "rmdir", "rename", "stat", "readlink", "getdents", "chown"}
WRITES = {"write", "dwrite", "writev", "awrite", "uring_write", "mwrite"}
NEVER = {errno.ENOSPC, errno.EROFS, errno.EACCES}
# Linux's numbers, whatever machine reads the logs.
GONE = {107: "ENOTCONN", 103: "ECONNABORTED", 116: "ESTALE"}
LINE = re.compile(r"(\d+)/(\d+): (\w+)(?:\([^)]*\))? (?!- )(.*?)( -?\d+)?( -?\d+)$")


def name(e):
    return GONE.get(e) or errno.errorcode.get(e, str(e))


def calls(away, outs):
    bad, seen, total, wrote = [], collections.Counter(), 0, 0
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
                wrote += op in WRITES
                continue
            seen[op, e] += 1
            if e == errno.EIO:
                if op in NAMES:
                    unsure.add(proc)
                if away == "lapse":
                    continue
            elif e == errno.ENOENT and proc not in unsure or e == errno.EEXIST and op in MAKES or e in GONE or e in NEVER:
                pass
            else:
                continue
            bad.append(f"{os.path.basename(out)}: {name(e)}: {line.strip()[:300]}")
    print(f"   {total} calls, {wrote} writes that worked; failed: " + (", ".join(f"{op} {name(e)} {n}" for (op, e), n in sorted(seen.items())) or "none"))
    if not total:
        bad.append("fsstress printed no call")
    elif not wrote:
        bad.append("no write worked, so no kill could lose one")
    for b in bad[:20]:
        print("   " + b)
    return len(bad)


def commits(check, logs, floor, stale=None):
    rows, history, sums, marks = collections.Counter(), collections.Counter(), None, {}
    for line in open(check):
        f = line.split()
        if f[:1] == ["seen"]:
            rows[tuple(map(int, f[1:]))] += 1
        elif f[:1] == ["history"]:
            history[tuple(map(int, f[1:]))] += 1
        elif f[:1] == ["mark"]:
            marks[int(f[1])] = int(f[2]), int(f[3])
        elif f[:1] == ["sums"]:
            sums = f[1:]
    acked = collections.Counter()
    for p in glob.glob(os.path.join(logs, "seen.*")):
        run = int(os.path.basename(p).split(".")[1])
        for line in open(p):
            f = line.split()
            acked[run, int(f[0])] += 1
    if stale:
        strays = [k for k in {tuple(map(int, f[1:])) for f in map(str.split, open(stale)) if f[:1] == ["stray"]} if rows[k] == 1 and k not in history and k[2] not in range(1, acked[k[:2]] + 1)]
        for k in strays:
            del rows[k]
        print(f"   excused: {len(strays)} rows of another table, on a page PostgreSQL took from its memory")
    # Each client of the marks load has one row, of its last transaction.
    told, back, marked = {}, [], 0
    for p in glob.glob(os.path.join(logs, "marks.*")):
        run = int(os.path.basename(p).split(".")[1])
        for line in open(p):
            c, marked = int(line.split()[0]), marked + 1
            r, s = told.get(c, (0, 0))
            told[c] = (run, s + 1 if r == run else 1) if run >= r else (r, s)
    for c, last in told.items():
        now = marks.get(c)
        if now is None or now < last or now[1] > (last[1] if now[0] == last[0] else 0) + 1:
            back.append((c, f"saw {last} commit, has {now}"))
    lost = [(r, c, s) for (r, c), n in acked.items() for s in range(1, n + 1) if (r, c, s) not in rows]
    # A client's last transaction may have committed with its answer lost.
    extra = [k for k in rows if k[2] > acked[k[:2]] + 1]
    n = sum(acked.values())
    print(f"   {n} transactions seen to commit, {len(lost)} lost, {sum(k in history for k in lost)} of them with a row in the history, {len(rows) - n + len(lost)} committed unseen; {marked} marks; balances {sums}")
    bad = 0
    for what, l in [
        ("lost", lost), ("twice", [k for k, n in rows.items() if n > 1]), ("never sent", extra),
        ("committed, its history row gone", [k for k in rows if k not in history]),
        ("twice in the history", [k for k, n in history.items() if n > 1]),
        ("clients whose last mark is gone", back),
        ("in the history alone", sorted(set(history) - set(rows) - set(lost))),
    ]:
        bad += len(l)
        if l:
            print(f"   {len(l)} {what} (run, client, number): {sorted(l)[:10]}")
    if sums is None or len(set(sums)) != 1:
        bad += 1
        print("   the balances do not add up")
    if not bad and n + marked < floor:
        bad = -1
        print(f"   pgbench saw {n + marked} transactions commit, fewer than {floor}, which shows little")
    return bad


def amcheck(out, stale):
    """Counts the lines of no stale page; pg_amcheck names the object, then indented what it found there."""
    pages, bad, there, explained = {f[2] for f in map(str.split, open(stale)) if f[:2] == ["stale", "seen"]}, 0, False, 0
    for line in open(out):
        if m := re.match(r'heap table "postgres\.public\.seen", block (\d+), offset \d+:$', line):
            there = m[1] in pages
        elif re.match(r'btree index "postgres\.public\.seen_pkey":$', line):
            there = None
        elif there is None and (m := re.match(r'\s+ERROR:  heap tuple \((\d+),\d+\) from table "seen" lacks matching index tuple within index "seen_pkey"$', line)) and m[1] in pages:
            explained += 1
        elif there and line[:1].isspace():
            explained += 1
        elif there is None and re.match(r"\s+(HINT|DETAIL):", line):
            pass
        else:
            bad += 1
            print("   not of a page PostgreSQL took from its memory:", line.rstrip())
    print(f"   excused: {explained} faults pg_amcheck found on a page PostgreSQL took from its memory")
    return bad or not explained


def windows(log, logs):
    """Prints how many of the server's panics at a data file's lost writes had other transactions commit just before, and
    after: what the moments between the fsync that tells of a loss and the server's end were tested with."""
    acks, panics = [], []
    for p in glob.glob(os.path.join(logs, "*.*")):
        for f in map(str.split, open(p)):
            acks.append(int(f[4]) + int(f[5]) / 1e6)
    for line in open(log, errors="replace"):
        if m := re.match(r'(\S+ \S+) UTC \[\d+\] PANIC:  could not \w+ file "base/', line):
            panics.append(datetime.datetime.fromisoformat(m[1] + "+00:00").timestamp())
    before = [sum(0 <= p - a < 1 for a in acks) for p in panics]
    after = [sum(0 < a - p < 0.5 for a in acks) for p in panics]
    print(f"   {len(panics)} times a data file's loss was told; {sum(n > 0 for n in before)} had a commit within 1 s before, {before} of them; {sum(n > 0 for n in after)} one within 0.5 s after, {after}")
    return sum(n > 0 for n in before), sum(n > 0 for n in after)


def late(path, other, s, pidfile, storage, explain, log, *cases):
    old, new, n = b"o" * 8192, b"n" * 8192, 0

    def send(pidfile, sig):
        os.kill(int(open(pidfile).read()), sig)

    def adopted(lapse=False):
        """Waits until the killed daemon's successor serves the mount, and returns how many requests the kernel resent."""
        nonlocal n
        n += 1
        with open(f"{s}.new", "w") as f:
            f.write("lapse" if lapse else "")
        os.rename(f"{s}.new", f"{s}.killed{n}")
        while not os.path.exists(f"{s}.go{n}"):
            # The run was cut off, its directory removed.
            if not os.path.isdir(os.path.dirname(s)):
                sys.exit(1)
            time.sleep(0.05)
        lines = [l for l in open(log, errors="replace") if " adopted at " in l]
        return int(re.search(r"resent requests: (\d+)", lines[-1])[1])

    def kill(lapse=False):
        send(pidfile, signal.SIGKILL)
        return adopted(lapse)

    def stack(tid):
        try:
            with open(f"/proc/self/task/{tid}/stack") as f:
                return f.read()
        except OSError:
            return ""

    def in_flight(request, prepare, call, done, first):
        """Returns what a call returned that the kernel sent to the successor again, or None when no try made one. The daemon
        is killed once it holds the call's own request, waiting for the storage node, which is stopped: request is the kernel's
        function for it, looked for in the caller's stack, as a call sends others before it, a truncate a GETXATTR. first says
        whether the first send is to have taken effect: done tells from the other node, before a successor runs. The storage
        node is let run for a moment at a time until the call is there; prepare makes a try's files and call's arguments."""
        def try_one(i):
            args, got, tid = prepare(i), [], []

            def run():
                tid.append(threading.get_native_id())
                got.append(said(call, *args))
            t = threading.Thread(target=run, daemon=True)
            try:
                send(storage, signal.SIGSTOP)
                t.start()
                for step in range(200):
                    time.sleep(0.02)
                    if got:
                        return None
                    if re.search(rf"\b{request}\+", stack(tid[0])):
                        break
                    send(storage, signal.SIGCONT)
                    time.sleep(0.0001 * (step % 5))
                    send(storage, signal.SIGSTOP)
                # Later, once the call holds what it reads, its transaction is what waits.
                if first and i % 4:
                    send(storage, signal.SIGCONT)
                    time.sleep(0.0001 * (i % 4))
                    send(storage, signal.SIGSTOP)
                    time.sleep(0.02)
                    if got:
                        return None
                send(pidfile, signal.SIGKILL)
            finally:
                send(storage, signal.SIGCONT)
                # The sudo that runs the node stopped itself with it, and would outlive the run so.
                with open(f"/proc/{open(storage).read().strip()}/stat") as f:
                    os.kill(int(f.read().rsplit(")", 1)[1].split()[1]), signal.SIGCONT)
            time.sleep(0.3)
            was = done(i)
            resent = adopted()
            t.join(60)
            if not got:
                return "no answer in 60 s"
            if got[0] == "0" and not done(i):
                return "0, but not done"
            return got[0] if resent and was == first or got[0] != "0" else None
        return next((got for got in map(try_one, range(40)) if got), None)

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

    def make(f, size):
        fd = os.open(path + f, os.O_RDWR | os.O_CREAT, 0o644)
        os.pwrite(fd, old * (size // 8192), 0)
        os.fsync(fd)
        return fd

    def buffered(f):
        """Returns the descriptor of a new file of two synced blocks whose next write the daemon buffers: it does while the
        node holds room granted to it, which the writes before it ask for."""
        fd = make(f, 0)
        for _ in range(40):
            os.pwrite(fd, old * 2, 0)
            time.sleep(0.05)
        os.fsync(fd)
        return fd

    def lose(case, block=0):
        """Returns a file whose acknowledged write of block a crash lost and the descriptor it was written through."""
        for i in range(5):
            f = f".{case}{i}"
            fd = buffered(f)
            os.pwrite(fd, new, block * 8192)
            kill(lapse=True)
            if not there(f, block):
                return f, fd
            os.close(fd)
        void(case, "no crash lost a write, so it shows nothing")
        return None, None

    def show(case, ok, text):
        print(f"{'pass' if ok else 'fail'} {case} {text}", flush=True)

    def size(f):
        try:
            return os.stat(other + f).st_size
        except OSError as e:
            return name(e.errno)

    def void(case, what):
        print(f"void {case} {what}", flush=True)

    def late_truncate(case):
        files = {}

        def prepare(i):
            files[i] = make(f".{case}{i}", 32768)
            return files[i], 8192
        os.ftruncate(*prepare("-before"))
        kill()
        before = size(f".{case}-before")
        got = in_flight("fuse_do_setattr", prepare, os.ftruncate, lambda i: size(f".{case}{i}") == 8192, False)
        if before == 8192 and not got:
            return void(case, "no crash met a truncate the store had not done")
        show(case, before == 8192 and got == "0", f"32768 bytes cut to 8192, then a crash: {before} on the other node; in flight at one, not yet done: {got}")

    def late_rename(case):
        def prepare(i):
            make(f".{case}{i}-old", 16384)
            make(f".{case}{i}-new", 8192)
            return f"{path}.{case}{i}-old", f"{path}.{case}{i}-new"

        def sizes(i):
            return size(f".{case}{i}-old"), size(f".{case}{i}-new")
        os.rename(*prepare("-before"))
        kill()
        want, before = ("ENOENT", 16384), sizes("-before")
        got = in_flight("fuse_rename(?:2|_common)", prepare, os.rename, lambda i: sizes(i) == want, False)
        if before == want and not got:
            return void(case, "no crash met a rename the store had not done")
        show(case, before == want and got == "0", f"a file of 16384 bytes renamed over one of 8192, then a crash; the sizes of both names on the other node: {before}; in flight at one, not yet done: {got}")

    def late_twice(case):
        bad, told = False, []
        for request, call, before, two, gone in [
            ("fuse_mkdir", os.mkdir, None, False, False), ("fuse_link", os.link, make, True, False), ("fuse_rename(?:2|_common)", os.rename, make, True, False),
            ("fuse_unlink", os.unlink, make, False, True), ("fuse_rmdir", os.rmdir, lambda f, _: os.mkdir(path + f), False, True),
        ]:
            what = call.__name__
            names = lambda i: [f".{case}-{what}{i}"] + [f".{case}-{what}{i}-to"] * two

            def prepare(i):
                if before:
                    before(names(i)[0], 8192)
                return [path + f for f in names(i)]
            got = in_flight(request, prepare, call, lambda i: os.path.exists(other + names(i)[-1]) != gone, True)
            if not got:
                return void(case, f"no crash fell between the store's {what} and its answer")
            bad = bad or got != "0"
            told.append(f"{what} {got}")
        show(case, not bad, "done before a crash and sent again after it: " + "; ".join(told))

    def late_synced(case):
        bad, empty, told = False, False, []
        for what, flags, sync in ("fsync", 0, os.fsync), ("fdatasync", 0, os.fdatasync), ("O_DSYNC", os.O_DSYNC, None):
            for i in range(5):
                f, beside = f".{case}-{what}{i}", f".{case}-{what}{i}-beside"
                fd, unsynced = buffered(f), buffered(beside)
                fd = os.open(path + f, os.O_RDWR | flags)
                os.pwrite(unsynced, new, 0)
                os.pwrite(fd, new, 0)
                if sync:
                    sync(fd)
                kill(lapse=True)
                kept, caught = there(f, 0), not there(beside, 0)
                if caught or not kept:
                    break
            bad, empty = bad or not kept, empty or not caught
            told.append(f"{what}: {'there' if kept else 'LOST'}{'' if caught else ', but so is the unsynced write beside it, so it shows nothing'}")
        print("fail" if bad else "void" if empty else "pass", case, "written, synced and then crashed, on the other node: " + "; ".join(told), flush=True)

    def late_fsync(case):
        f, fd = lose(case)
        if not f:
            return
        got = said(os.fsync, os.open(path + f, os.O_RDWR))
        show(case, got != "0" or there(f, 0), f"a write is lost; fsync through a descriptor opened after the crash: {got}; through the one that wrote: {said(os.fsync, fd)}")

    def late_dsync(case):
        f, fd = lose(case)
        if not f:
            return
        got = said(os.pwrite, os.open(path + f, os.O_RDWR | os.O_DSYNC), new, 8192)
        kill()
        ok = there(f, 1)
        show(case, ok or got != "0", f"a write is lost; the next one, with O_DSYNC: {got}; after a second crash it is {'there' if ok else 'lost'} on the other node")

    def late_size(case):
        f, fd = lose(case, 2)
        if not f:
            return
        def size(call):
            try:
                return str(call(os.open(path + f, os.O_RDWR)))
            except OSError as e:
                return name(e.errno)
        end = size(lambda new: os.lseek(new, 0, os.SEEK_END))
        show(case, end != "16384", f"a write that made the file 24576 bytes is lost; opened after the crash, lseek to its end: {end}; fstat, not judged, as an open sends the same request: {size(lambda new: os.fstat(new).st_size)}")

    def late_held(case):
        f, fd = lose(case)
        if not f:
            return
        held, tells = os.open(path + f, os.O_RDWR), os.open(path + f, os.O_RDWR)
        told, got = said(os.fsync, tells), said(os.pread, held, 8192, 0)
        show(case, "0" not in (told, got), f"a write is lost; of two descriptors opened after the crash, an fsync through one: {told}; then a read through the other: {'the old bytes' if got == '0' else got}")

    def late_read(case):
        f, fd = lose(case)
        if not f:
            return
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

    late_read_open = late_read
    run = locals()
    for case in cases:
        run[case.replace("-", "_")](case)


def selftest():
    with tempfile.TemporaryDirectory() as d:
        def out(*lines):
            with open(f"{d}/out", "w") as f:
                f.write("".join(l + "\n" for l in lines))
            return [f"{d}/out"]
        good = ["0/1: creat f0 x:0 0 0", "0/1: creat add id=0,parent=-1", "0/2: unlink - no file", "1/4: rename(EXCHANGE) d1/f2 to f3 0", "0/3: fsync f0 0", "0/4: write f0 [1,2] 0"]
        for away, lines, want in [
            ("short", good, 0), ("short", ["io_uring isn't supported by kernel"], 1),
            ("lapse", good + ["0/5: creat f1 x:0 17 0"], 1), ("short", good + ["0/5: mkdir d1 17"], 1), ("short", good + ["0/5: rename(NOREPLACE) f0 to d1/f2 2"], 1),
            ("short", good + ["0/5: symlink d1/l2 2"], 1), ("short", good + ["0/5: unlink f0 5"], 1), ("short", good + ["0/5: fsync f0 5"], 1), ("lapse", good + ["0/5: fsync f0 5"], 0), ("lapse", good + ["0/5: unlink f0 5", "0/6: unlink f0 2"], 0),
            ("lapse", good + ["1/5: unlink f0 5", "0/6: unlink f0 2"], 1), ("short", good + ["0/5: write f0 [1,2] 28"], 1), ("lapse", good + ["0/5: creat f1 x:0 13 0"], 1),
            ("short", good[:-1], 1), ("lapse", good[:-1] + ["0/3: write f0 [1,2] 5"], 1), ("lapse", good + ["0/5: write f0 [1,2] 107"], 1),
        ]:
            got = calls(away, out(*lines))
            assert got == want, (away, lines, got)
        os.mkdir(f"{d}/seen")
        with open(f"{d}/seen/seen.1.77", "w") as f:
            f.write("0 1 900 0 1 1\n0 2 900 0 1 2\n3 1 900 0 1 1\n")
        rows = ["sums 5 5 5 5", "seen 1 0 1", "seen 1 0 2", "seen 1 3 1", "seen 1 3 2"]
        rows += [r.replace("seen", "history") for r in rows[1:]]
        for lines, want in [(rows, 0), (rows[:2] + rows[3:], 1), (rows[:-1], 1), (rows + ["seen 1 0 1"], 1), (rows + ["seen 1 0 4", "history 1 0 4"], 1), (["sums 5 5 4 5"] + rows[1:], 1), (rows[1:], 1),
                            (rows + ["history 1 0 1"], 1), (rows + ["history 1 0 3"], 1), (["sums 5 5 5 5"], 3), ([], 4)]:
            got = commits(out(*lines)[0], f"{d}/seen", 3)
            assert got == want, (lines, got)
        assert commits(out(*rows)[0], f"{d}/seen", 4) == -1
        for run, lines in (1, "0 1 900 0 100 1\n0 2 900 0 100 2\n"), (2, "0 1 900 0 1767261600 900000\n1 1 900 0 1767261601 200000\n"):
            with open(f"{d}/seen/marks.{run}.78", "w") as f:
                f.write(lines)
        for marks, want in [(["mark 0 2 1", "mark 1 2 2"], 0), (["mark 0 3 1", "mark 1 2 1"], 0), (["mark 0 1 2", "mark 1 2 1"], 1), (["mark 0 2 1"], 1), (["mark 0 2 3", "mark 1 2 1"], 1)]:
            got = commits(out(*rows, *marks)[0], f"{d}/seen", 3)
            assert got == want, (marks, got)
        assert windows(out('2026-01-01 10:00:01.000 UTC [9] PANIC:  could not fsync file "base/5/9": Input/output error',
                           '2026-01-01 10:00:09.000 UTC [9] PANIC:  could not fsync file "base/5/9": Input/output error',
                           "2026-01-01 10:00:01.000 UTC [9] PANIC:  could not fdatasync file \"00\": Input/output error")[0], f"{d}/seen") == (1, 1)
    print("posix-kills: selftest ok")


if __name__ == "__main__":
    cmd, args = sys.argv[1], sys.argv[2:]
    if cmd == "--selftest":
        selftest()
    else:
        bad = {"calls": lambda: calls(args[0], args[1:]), "commits": lambda: commits(args[0], args[1], int(args[2]), *args[3:]), "amcheck": lambda: amcheck(*args), "windows": lambda: windows(*args) and None, "late": lambda: late(*args)}[cmd]()
        sys.exit(3 if bad == -1 else bool(bad))
