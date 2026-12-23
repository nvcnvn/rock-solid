"""Drives notifyfs through #185's fill window (staged with daemon-held requests), the deadlock checks
against issue #21, and the stress and cost runs. usage: python3 run.py <out dir of build.sh> [staged|deadlock|stress|cost|control|lastpage]..."""
import mmap, os, platform, re, subprocess, sys, threading, time

OUT = os.path.abspath(sys.argv[1])
W = os.path.join(OUT, "work")
PG = 4096


class Daemon:
    def __init__(self):
        os.makedirs(W, exist_ok=True)
        self.mnt = os.path.join(W, "mnt")
        os.makedirs(self.mnt, exist_ok=True)
        subprocess.run(["fusermount3", "-u", "-q", self.mnt])
        self.ctl, self.ack = os.path.join(W, "ctl"), os.path.join(W, "ack")
        for p in (self.ctl, self.ack):
            if not os.path.exists(p):
                os.mkfifo(p)
        self.backing = os.path.join(W, "backing")
        self.set_backing(b"A" * 3 * PG)
        self.p = subprocess.Popen([os.path.join(OUT, "notifyfs"), self.mnt, self.backing, self.ctl, self.ack,
                                   os.path.join(W, "notifyfs.log")])
        for _ in range(100):
            if os.path.exists(self.path):
                break
            time.sleep(0.05)

    @property
    def path(self):
        return os.path.join(self.mnt, "f")

    def set_backing(self, data):
        with open(self.backing, "r+b" if os.path.exists(self.backing) else "wb") as f:
            f.truncate(0)
            f.write(data)

    def cmd(self, c):
        with open(self.ctl, "w") as f:
            f.write(c + "\n")
        with open(self.ack) as f:
            return f.readline().strip()

    def stop(self):
        subprocess.run(["fusermount3", "-u", self.mnt])
        self.p.wait(timeout=10)


class T(threading.Thread):
    def __init__(self, fn):
        super().__init__(daemon=True)
        self.fn, self.result, self.t0, self.dt = fn, None, None, None

    def run(self):
        self.t0 = time.monotonic()
        self.result = self.fn()
        self.dt = time.monotonic() - self.t0


def go(fn):
    t = T(fn)
    t.start()
    return t


def check(label, got, want):
    ok = got == want
    print(f"  [{'OK ' if ok else 'STALE'}] {label}: got={got[:1]!r}x{len(got)} want={want[:1]!r}x{len(want)}")
    return ok


def ropen(d):
    fd = os.open(d.path, os.O_RDONLY)
    os.posix_fadvise(fd, 0, 0, os.POSIX_FADV_RANDOM)
    return fd


def reopen_without_keep(d):
    d.cmd("keep 0")
    os.close(os.open(d.path, os.O_RDONLY))
    d.cmd("keep 1")


def fresh(d, rule):
    d.set_backing(b"A" * 3 * PG)
    for c in (f"rule {rule}", "quiet 0", "keep 1", "ttl 0", "unmark", "hold_read -1 0", "hold_getattr 0",
              "notify_delay 0", "reads_wait_write 0", "inval", "zero"):
        d.cmd(c)


def staged(d, rule, overlap=False, via_mmap=False):
    """#185: W's write() of pages 0-1 fills page 0, then waits on page 1, locked by R1's held READ; an open
    without keep_cache drops page 0; R2 reads page 0 back old; W's WRITE arrives. Then a read of page 0."""
    fresh(d, rule)
    fr, fr1, fw = ropen(d), ropen(d), os.open(d.path, os.O_WRONLY)
    m = mmap.mmap(fr, 3 * PG, mmap.MAP_SHARED, mmap.PROT_READ) if via_mmap else None
    os.pread(fr, PG, 0)
    d.cmd(f"hold_read {PG} 400")
    r1 = go(lambda: os.pread(fr1, PG, PG))
    time.sleep(0.05)
    w = go(lambda: os.pwrite(fw, b"B" * 2 * PG, 0))
    time.sleep(0.05)
    d.cmd("keep 0")
    o = go(lambda: os.close(os.open(d.path, os.O_RDONLY)))
    time.sleep(0.05)
    d.cmd("keep 1")
    r2 = os.pread(fr, PG, 0)
    in_window = w.is_alive()
    for t in (r1, w, o):
        t.join()
    if overlap:
        d.cmd("hold_getattr 300")
        r3 = go(lambda: os.pread(fr, PG, 0))
        time.sleep(0.1)
        os.pwrite(fw, b"C" * PG, 2 * PG)
        r3.join()
        got = r3.result
    else:
        got = m[0:PG] if via_mmap else os.pread(fr, PG, 0)
    print(f"   R2 read page 0 inside the window: {in_window}, got={r2[:1]!r}; write() took {w.dt * 1000:.0f} ms")
    ok = check("read of page 0 after the write returned", got, b"B" * PG)
    print("   " + d.cmd("stats").split(" |")[0])
    if m:
        m.close()
    for fd in (fr, fr1, fw):
        os.close(fd)
    return ok


def run_staged(d):
    for title, kw in (("S1 plain read after the write", {}),
                      ("S2 the read's GETATTR overlaps the writer's next write (#185)", {"overlap": True}),
                      ("M1 read through a shared mapping", {"via_mmap": True})):
        print(f"\n=== {title}")
        for rule in ("none", "mtime", "notify"):
            print(f" rule={rule}")
            staged(d, rule, **kw)


def marked_and_read(d, fr, pages):
    reopen_without_keep(d)
    d.cmd("inval")
    for p in pages:
        os.pread(fr, PG, p * PG)


def deadlock_partial(d, rule):
    """D1: page 0 read since the mark; another thread writes [0, 6000): page 1 is partial and uncached, so the
    kernel keeps it locked until the WRITE's reply."""
    fresh(d, rule)
    fr, fw = ropen(d), os.open(d.path, os.O_WRONLY)
    marked_and_read(d, fr, [0])
    w = go(lambda: os.pwrite(fw, b"X" * 6000, 0))
    w.join()
    st = d.cmd("stats")
    print(f"  rule={rule}: write() {w.dt * 1000:.1f} ms; {st.split(' cpu_s')[0]}; inval_us {st.split('inval_us ')[1]}")
    check("  page 0 after", os.pread(fr, PG, 0), b"X" * PG)
    os.close(fr), os.close(fw)


def held_read_in_range(d, rule):
    """D2: a READ of page 2, unrelated to the write, is held 300 ms by the daemon while a fired WRITE of pages 0-1
    drops pages: the drop waits for that READ's page lock, but other daemon threads answer it."""
    fresh(d, rule)
    fr, fr1, fw = ropen(d), ropen(d), os.open(d.path, os.O_WRONLY)
    marked_and_read(d, fr, [0])
    d.cmd(f"hold_read {2 * PG} 300")
    r = go(lambda: os.pread(fr1, PG, 2 * PG))
    time.sleep(0.05)
    w = go(lambda: os.pwrite(fw, b"X" * 2 * PG, 0))
    w.join(), r.join()
    st = d.cmd("stats")
    print(f"  rule={rule}: write() {w.dt * 1000:.1f} ms; {st.split(' cpu_s')[0]}; inval_us {st.split('inval_us ')[1]}")
    os.close(fr), os.close(fr1), os.close(fw)


def read_waits_for_write(d, wait):
    """D3: rock-solid holds a READ behind a WRITE of its bytes sent before it. The fired WRITE's drop is delayed
    200 ms; meanwhile an open without keep_cache drops pages 0-1 and a reader reads page 0 again."""
    fresh(d, "notify")
    d.cmd(f"reads_wait_write {wait}")
    d.cmd("notify_delay 200")
    fr, fr1, fw = ropen(d), ropen(d), os.open(d.path, os.O_WRONLY)
    marked_and_read(d, fr, [0])
    w = go(lambda: os.pwrite(fw, b"X" * 2 * PG, 0))
    time.sleep(0.05)
    reopen_without_keep(d)
    r = go(lambda: os.pread(fr1, PG, 0))
    w.join(), r.join()
    st = d.cmd("stats")
    print(f"  reads_wait_write={wait}: write() {w.dt * 1000:.0f} ms, read {r.dt * 1000:.0f} ms; {st.split(' cpu_s')[0]}; inval_us {st.split('inval_us ')[1]}")
    check("  page 0 read during the drop", r.result, b"X" * PG)
    os.close(fr), os.close(fr1), os.close(fw)


def run_deadlock(d):
    print("\n=== D1 drop over the WRITE's own partial last page")
    for rule in ("notify", "notify_write", "notify_file"):
        deadlock_partial(d, rule)
    print("\n=== D2 an unrelated READ in flight, held 300 ms")
    for rule in ("notify", "notify_file"):
        held_read_in_range(d, rule)
    print("\n=== D3 a READ the daemon holds behind the fired WRITE")
    for wait in (1, 0):
        read_waits_for_write(d, wait)


def stress(d, rule, secs, pages, readers, mreaders, openers, gap_us, max_write, max_read, keep=0):
    d.set_backing(b"\0" * pages * PG)
    for c in (f"rule {rule}", "quiet 1", f"keep {keep}", "ttl 0", "unmark", "hold_read -1 0", "hold_getattr 0",
              "notify_delay 0", "reads_wait_write 0", "inval"):
        d.cmd(c)
    if not keep:
        os.close(os.open(d.path, os.O_RDONLY))
    d.cmd("zero")
    cpu0 = float(re.search(r"cpu_s=([\d.]+)", d.cmd("stats")).group(1))
    out = subprocess.run([os.path.join(OUT, "stress"), d.path, str(secs), str(pages), str(readers), str(mreaders),
                          str(openers), str(gap_us), str(max_write), str(max_read)],
                         capture_output=True, text=True, timeout=secs + 120).stdout
    st = d.cmd("stats")
    cpu = float(re.search(r"cpu_s=([\d.]+)", st).group(1)) - cpu0
    lines = out.rstrip().split("\n")
    print(f" rule={rule}")
    for l in lines[:-1][:4]:
        print(l)
    print(lines[-1])
    ops = sum(int(x) for x in re.findall(r"(?:writes|reads|mmap_reads)=(\d+)", lines[-1]))
    print(f"   daemon: {st}; cpu {cpu:.2f} s, {cpu * 1e6 / max(ops, 1):.2f} us/op")


def run_stress(d, rules=("none", "mtime", "notify", "notify+after", "mtime+notify+after")):
    for title, args in (("X1 16 pages, 4 readers, 1 mapped reader, 2 openers back to back", (16, 4, 1, 2, 0, 3 * PG, 2 * PG)),
                        ("X2 16 pages, 4 readers, 2 openers, 1-page writes", (16, 4, 0, 2, 0, PG, 2 * PG))):
        print(f"\n=== {title}, 30 s")
        for rule in rules:
            stress(d, rule, 30, *args)


def run_cost(d):
    for title, args, keep in (
            ("C1 plain mixed load: 64 MiB file, 4 readers, 1 writer, random 8 B-16 KiB, opens with keep_cache", (16384, 4, 0, 0, 0, 4 * PG, 4 * PG), 1),
            ("C2 same, an open without keep_cache every 100 ms", (16384, 4, 0, 1, 100000, 4 * PG, 4 * PG), 0),
            ("C3 hot 64 KiB file, 4 readers, an open without keep_cache every 100 ms", (16, 4, 0, 1, 100000, 4 * PG, 4 * PG), 0)):
        print(f"\n=== {title}, 20 s")
        for rule in ("mtime", "notify+after"):
            stress(d, rule, 20, *args, keep=keep)


def main():
    u = platform.uname()
    print(f"# kernel {u.release} {u.machine}, libfuse {subprocess.run(['fusermount3', '-V'], capture_output=True, text=True).stdout.strip()}, {time.strftime('%Y-%m-%d')}")
    d = Daemon()
    try:
        for part in sys.argv[2:] or ["staged", "deadlock", "stress", "cost"]:
            {"staged": run_staged, "deadlock": run_deadlock, "stress": run_stress, "cost": run_cost,
             "control": lambda d: run_stress(d, ("none", "mtime")),
             "lastpage": lambda d: run_stress(d, ("notify", "notify+after", "mtime+notify+after"))}[part](d)
            sys.stdout.flush()
    finally:
        d.stop()


main()
