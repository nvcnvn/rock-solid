"""#185's reproducer on NFSv4.2: this host's knfsd exports an ext4 loop device, behind dm-delay, to two clients, each in
network and UTS namespaces of its own, so each has its own NFS client state and page cache. Needs root, nfsd, the NFS
client, veth and dm-delay. leases=0 has the server grant no delegation, without which a client revalidates at each open
and drops its pages at each lock.
usage: python3 nfs.py <out dir of build.sh> [ext4|staged|same|two]... [secs=N] [rounds=N] [leases=1] [lockers=N]"""
import ctypes, fcntl, mmap, os, platform, struct, subprocess, sys, threading, time

PG = 4096
ARGS = dict(a.split("=") for a in sys.argv[2:] if "=" in a)
OUT, PARTS = os.path.abspath(sys.argv[1]), [a for a in sys.argv[2:] if "=" not in a] or ["ext4", "staged", "same", "two"]
SECS, ROUNDS, LEASES, LOCKERS = (int(ARGS.get(k, d)) for k, d in (("secs", 30), ("rounds", 40), ("leases", 0), ("lockers", 1)))
W = os.path.join(OUT, "nfs")
A, B = os.path.join(W, "a"), os.path.join(W, "b")


def sh(cmd, check=True):
    r = subprocess.run(cmd, shell=True, capture_output=True, text=True)
    if check and r.returncode:
        sys.exit(f"{cmd}\n{r.stdout}{r.stderr}")
    return r.stdout


def write(path, text):
    with open(path, "w") as f:
        f.write(text)


def read_delay(ms, op="reload"):
    """Has the export's disk hold each read for ms, and no write, and read nothing ahead (a new table resets that)."""
    sh(f"dmsetup {op} rs-export --table '0 {(1 << 30) // 512} delay /dev/loop0 0 {ms} /dev/loop0 0 0'"
       + (" && dmsetup mknodes" if op == "create" else " && dmsetup resume rs-export") + " && blockdev --setra 0 /dev/mapper/rs-export")


def setup():
    for m in ("nfsd", "nfs", "nfsv4", "veth", "dm_delay"):
        sh(f"modprobe {m}")
    for d in ("export", "a", "b"):
        os.makedirs(f"{W}/{d}", exist_ok=True)
    sh(f"truncate -s 1G {W}/ext4 && mkfs.ext4 -q -F {W}/ext4 && losetup /dev/loop0 {W}/ext4")
    read_delay(0, "create")
    sh(f"mount /dev/mapper/rs-export {W}/export")
    if not os.path.exists("/proc/fs/nfsd/threads"):
        sh("mount -t nfsd nfsd /proc/fs/nfsd")
    write("/proc/sys/fs/leases-enable", str(LEASES))
    write("/proc/fs/nfsd/nfsv4leasetime", "10")
    write("/proc/fs/nfsd/nfsv4gracetime", "10")
    sh(f"exportfs -o rw,sync,no_subtree_check,no_root_squash,fsid=7001 10.185.0.0/16:{W}/export")
    sh("rpc.mountd -N 2 -N 3 && rpc.nfsd -N 3 -V 4.2 8")
    for i, (ns, mnt) in enumerate((("rs-a", A), ("rs-b", B)), 1):
        sh(f"ip netns add {ns} && ip link add {ns} type veth peer name eth0 netns {ns}")
        sh(f"ip addr add 10.185.{i}.1/24 dev {ns} && ip link set {ns} up")
        sh(f"ip -n {ns} addr add 10.185.{i}.2/24 dev eth0 && ip -n {ns} link set eth0 up")
        sh(f"nsenter --net=/run/netns/{ns} unshare --uts sh -c "
           f"'hostname {ns} && mount -t nfs -o vers=4.2 10.185.{i}.1:{W}/export {mnt}'")
    print("# " + "\n# ".join(l for l in sh("grep nfs4 /proc/mounts").splitlines()))
    if os.stat(A).st_dev == os.stat(B).st_dev:
        sys.exit("the two mounts share one superblock, so one cache")


def teardown():
    sh(f"umount {A}; umount {B}; rpc.nfsd 0; pkill -x rpc.mountd; exportfs -ua; umount {W}/export; dmsetup remove rs-export; losetup -d /dev/loop0; "
       "ip netns del rs-a; ip netns del rs-b; ip link del rs-a; ip link del rs-b", check=False)


def events(mnt):
    """How often the client dropped a file's pages on a mount (datainvalidates), from /proc/self/mountstats."""
    mine = False
    for l in open("/proc/self/mountstats"):
        if l.startswith("device "):
            mine = f" mounted on {mnt} " in l
        elif mine and l.split()[:1] == ["events:"]:
            e = [int(x) for x in l.split()[1:]]
            return {"drops": e[2]}


class T(threading.Thread):
    def __init__(self, fn):
        super().__init__(daemon=True)
        self.fn, self.result = fn, None
        self.t0 = self.t1 = time.monotonic()
        self.start()

    def run(self):
        self.result = self.fn()
        self.t1 = time.monotonic()


class Mapping:
    """A shared mapping read by memcpy through ctypes, which lets other threads run during a fault, as mmap's slices do not."""
    libc = ctypes.CDLL(None, use_errno=True)
    libc.mmap.restype = ctypes.c_void_p
    libc.mmap.argtypes = [ctypes.c_void_p, ctypes.c_size_t, ctypes.c_int, ctypes.c_int, ctypes.c_int, ctypes.c_long]
    libc.madvise.argtypes = [ctypes.c_void_p, ctypes.c_size_t, ctypes.c_int]
    libc.munmap.argtypes = [ctypes.c_void_p, ctypes.c_size_t]
    libc.memcpy.argtypes = [ctypes.c_void_p, ctypes.c_void_p, ctypes.c_size_t]

    def __init__(self, fd, n):
        self.n, self.at = n, self.libc.mmap(None, n, mmap.PROT_READ, mmap.MAP_SHARED, fd, 0)
        if self.at == ctypes.c_void_p(-1).value or self.libc.madvise(self.at, n, mmap.MADV_RANDOM):
            sys.exit("mmap")

    def read(self, page):
        b = ctypes.create_string_buffer(PG)
        self.libc.memcpy(b, self.at + page * PG, PG)
        return b.raw

    def close(self):
        self.libc.munmap(self.at, self.n)


def lock_once(path):
    fd = os.open(path, os.O_RDONLY)
    for t in (fcntl.F_RDLCK, fcntl.F_UNLCK):
        fcntl.fcntl(fd, fcntl.F_OFD_SETLKW, struct.pack("hhqqi4x", t, os.SEEK_SET, 1 << 40, 1, 0))
    os.close(fd)


def staged(r1_mapped, r2_mapped):
    """The README's S1 and M1 on client A: R1's read of page 1 is held 400 ms by the server's disk; 50 ms apart, W's
    write() of pages 0-1 starts, a lock of a byte past the file drops A's pages and R2 reads page 0. Once the write()
    has returned, page 0 is read again as R2 did."""
    path, stale, r2_first, r2_new, dropped, took = os.path.join(A, "staged"), 0, 0, 0, 0, []
    for _ in range(ROUNDS):
        with open(os.path.join(B, "staged"), "wb") as f:
            f.write(b"A" * 3 * PG)
            f.flush()
            os.fsync(f.fileno())
        fr, fr1, fw = os.open(path, os.O_RDONLY), os.open(path, os.O_RDONLY), os.open(path, os.O_WRONLY)
        srv = os.open(f"{W}/export/staged", os.O_RDONLY)
        os.posix_fadvise(srv, 0, 0, os.POSIX_FADV_DONTNEED)
        os.close(srv)
        for fd in (fr, fr1):
            os.posix_fadvise(fd, 0, 0, os.POSIX_FADV_RANDOM)
        os.posix_fadvise(fr, 0, 0, os.POSIX_FADV_DONTNEED)
        m = Mapping(fr, 3 * PG) if r1_mapped or r2_mapped else None

        def read(fd, page, mapped):
            return m.read(page) if mapped else os.pread(fd, PG, page * PG)

        if read(fr, 0, r2_mapped) != b"A" * PG:
            sys.exit("round not set up")
        before = events(A)["drops"]
        r1 = T(lambda: read(fr1, 1, r1_mapped))
        time.sleep(0.05)
        w = T(lambda: os.pwrite(fw, b"B" * 2 * PG, 0))
        time.sleep(0.05)
        lk = T(lambda: lock_once(path))
        time.sleep(0.05)
        r2 = T(lambda: read(fr, 0, r2_mapped))
        w.join()
        got = read(fr, 0, r2_mapped)
        for t in (r1, lk, r2):
            t.join()
        if r2.t1 < w.t1:
            r2_first += 1
            r2_new += r2.result == b"B" * PG
        dropped += events(A)["drops"] > before
        stale += got != b"B" * PG
        took.append((w.t1 - w.t0) * 1000)
        if m:
            m.close()
        for fd in (fr, fr1, fw):
            os.close(fd)
    took.sort()
    print(f"  stale={stale} of {ROUNDS} rounds; R2 returned before the write() in {r2_first}, with the new bytes in {r2_new}; "
          f"pages dropped in {dropped}; write() p50 {took[len(took) // 2]:.0f} ms")


X = (("X1 16 pages, 4 readers, 1 mapped reader, 2 openers, writes up to 3 pages", (16, 4, 1, 2, 0, 3 * PG, 2 * PG)),
     ("X2 16 pages, 4 readers, 2 openers, 1-page writes", (16, 4, 0, 2, 0, PG, 2 * PG)))


def stress(path, args):
    r = subprocess.run([f"{OUT}/stress", path, str(SECS)] + [str(x) for x in args] + [str(LOCKERS)],
                       capture_output=True, text=True, timeout=SECS + 120)
    print(r.stdout.rstrip() + "\n" + r.stderr.rstrip())


def same(args):
    """The README's X1 and X2 on client A with lockers, while client B rewrites a page past those checked every 2 ms."""
    pages, fb = args[0], os.path.join(B, "f")
    with open(fb, "wb") as f:
        f.write(b"\0" * (pages + 1) * PG)
    done, changes = threading.Event(), [0]

    def change():
        while not done.is_set():
            fd = os.open(fb, os.O_WRONLY)
            os.pwrite(fd, os.urandom(8), pages * PG)
            os.close(fd)
            changes[0] += 1
            time.sleep(0.002)

    before, t = events(A), T(change)
    stress(os.path.join(A, "f"), args)
    done.set(), t.join()
    print(f"  client B's changes={changes[0]}; client A's page drops={events(A)['drops'] - before['drops']}")


def two(mode, noise):
    before = events(B)
    r = subprocess.run([f"{OUT}/nfs-stress", mode, f"{A}/g", f"{B}/g", str(SECS), "16", "3", str(noise)],
                       capture_output=True, text=True, timeout=SECS + 120)
    print(r.stdout.rstrip() + r.stderr)
    print(f"  client B's page drops={events(B)['drops'] - before['drops']}")


def main():
    print(f"# kernel {platform.release()} {platform.machine()}, {os.cpu_count()} CPUs, {sh('mount.nfs -V').strip()}, "
          f"leases-enable={LEASES}, lockers={LOCKERS}, {time.strftime('%Y-%m-%d')}", flush=True)
    try:
        setup()
        for title, args in X if "ext4" in PARTS else ():
            print(f"\n=== E{title}, on ext4, {SECS} s (expected: 0 stale)")
            with open(f"{W}/export/f", "wb") as f:
                f.write(b"\0" * args[0] * PG)
            stress(f"{W}/export/f", args)
            sys.stdout.flush()
        if "staged" in PARTS:
            read_delay(400)
            for title, r1, r2 in (("NS1 R1 and R2 read()", False, False), ("NS2 R1 a mapped read, R2 read()", True, False),
                                  ("NM1 R1 and R2 mapped reads", True, True)):
                print(f"\n=== {title} (expected: 0 stale)")
                staged(r1, r2)
                sys.stdout.flush()
            read_delay(0)
        for title, args in X if "same" in PARTS else ():
            print(f"\n=== N{title}, on one NFS client, {SECS} s (expected: 0 stale)")
            same(args)
            sys.stdout.flush()
        if "two" in PARTS:
            for mode, noise, want in (("open", 1, "0 stale"), ("lock", 1, "0 stale"), ("slot", 1, "0 stale"),
                                      ("held", 0, "stale, NFS promises nothing")):
                print(f"\n=== NT-{mode} writer on client A, 3 readers on client B, {SECS} s (expected: {want})")
                two(mode, noise)
                sys.stdout.flush()
    finally:
        teardown()


main()
