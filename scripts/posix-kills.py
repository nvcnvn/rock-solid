#!/usr/bin/env python3
"""posix-kills.py: the checks of scripts/posix-kills.sh.

  calls short|lapse OUT...   read fsstress -v outputs and fail on a call a restart must not fail. Each process works in
                             a directory of its own on names it never uses twice, so no create finds its name taken, no
                             call on a file it holds finds it missing, and none loses its connection. EIO is owed only
                             by a call on file data, whose writes a kill lost; past the lease (lapse) any call may take
                             it, and what a process then holds is unknown to it, so a missing file is let pass after one.
  commits CHECK DIR [LOG...] read check.sql's output and pgbench's logs (seen.<run>.*, in DIR) and fail on a
                             transaction pgbench saw commit that the table lacks or holds twice, on one no client can
                             have sent, on one whose history row is gone, and on balances that do not add up; for a
                             history row gone, print from the LOGs (PostgreSQL's and the kills', in UTC) the kills and
                             the checkpoints after its commit, with each fsync of its file that succeeded
  late FILE OTHER S PIDFILE EXPLAIN LOG  cases of a file whose write a crash lost, nobody told yet, each printed as pass
                             or fail, failing too when no crash lost one. Opened after the crash, the first descriptor
                             still open, an fsync does not return 0 (late-fsync), and a write with O_DSYNC that
                             returns has its block in OTHER, the file on another node, after a second crash
                             (late-dsync), and its size from before a lost write that extended it is not
                             given as if nothing was lost (late-size). And `cat` fails with EIO until the command that EXPLAIN (explain mount) and
                             the daemon's LOG name for the file has printed that error, then works, with the writer
                             gone (late-read) and there (late-read-open). It kills the daemon of PIDFILE, making
                             S.killed<n> and waiting for S.go<n>
  --selftest                 both checks fail on what they are for
"""
import collections, datetime, errno, glob, os, re, signal, subprocess, sys, tempfile, time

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


def after(k, at, path, events):
    """Prints what befell history row k's file from its commit at time `at` to the second checkpoint after the next kill."""
    at = datetime.datetime.fromtimestamp(at, datetime.timezone.utc).strftime("%F %T.%f")[:23]
    print(f"   {k} was seen to commit at {at}; its file is {path}; then:")
    lines = sorted(l.rstrip() for e in events for l in open(e, errors="replace") if re.match(r"\d{4}-", l) and l[:23] >= at)
    killed = done = 0
    for l in lines:
        if "daemon is killed" in l:
            killed += 1
        elif "checkpoint complete" in l:
            done += bool(killed)
        elif not re.search(r"checkpoint starting|PANIC|FATAL.*recovery|redo (starts|done)", l) and f"file={path} " not in l:
            continue
        print("     " + l[:330])
        if done == 2:
            break


def commits(check, logs, *events):
    rows, history, files, sums = collections.Counter(), set(), {}, None
    for line in open(check):
        f = line.split()
        if f[:1] == ["seen"]:
            rows[tuple(map(int, f[1:]))] += 1
        elif f[:1] == ["history"]:
            history.add(tuple(map(int, f[1:])))
        elif f[:1] == ["file"]:
            files[f[1]] = f[2]
        elif f[:1] == ["sums"]:
            sums = f[1:]
    acked, when = collections.Counter(), {}
    for p in glob.glob(os.path.join(logs, "seen.*")):
        run = int(os.path.basename(p).split(".")[1])
        for line in open(p):
            f = line.split()
            acked[run, int(f[0])] += 1
            when[run, int(f[0]), acked[run, int(f[0])]] = int(f[4]) + int(f[5]) / 1e6
    lost = [(r, c, s) for (r, c), n in acked.items() for s in range(1, n + 1) if (r, c, s) not in rows]
    twice = [k for k, n in rows.items() if n > 1]
    # A client's last transaction may have committed with its answer lost.
    extra = [k for k in rows if k[2] > acked[k[:2]] + 1]
    gone = sorted(k for k in rows if k not in history)
    n = sum(acked.values())
    print(f"   {n} transactions seen to commit, {len(lost)} lost, {len(rows) - n + len(lost)} committed unseen, {len(twice)} twice; balances {sums}")
    for what, l in ("lost", lost), ("twice", twice), ("never sent", extra), ("committed, its history row gone", gone):
        if l:
            print(f"   {len(l)} {what} (run, client, number): {sorted(l)[:10]}")
    for k in gone[:3]:
        if k in when:
            after(k, when[k], files.get("pgbench_history", "?"), events)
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
        sizes = {}
        for what, size in ("lseek to the end", lambda: os.lseek(os.open(path + f, os.O_RDWR), 0, os.SEEK_END)), ("fstat", lambda: os.fstat(os.open(path + f, os.O_RDWR)).st_size):
            try:
                sizes[what] = size()
            except OSError as e:
                sizes[what] = name(e.errno)
        show(case, 16384 not in sizes.values(), f"a write that made the file 24576 bytes is lost; opened after the crash, {', '.join(f'{k}: {v}' for k, v in sizes.items())}")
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
            repair = re.search(rf"find \S+ -xdev -inum {os.stat(path + f).st_ino} -exec sync {{}} ';'", out)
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
    print("posix-kills: selftest ok")


if __name__ == "__main__":
    cmd, args = sys.argv[1], sys.argv[2:]
    if cmd == "--selftest":
        selftest()
    else:
        sys.exit(bool({"calls": lambda: calls(args[0], args[1:]), "commits": lambda: commits(*args), "late": lambda: late(*args)}[cmd]()))
