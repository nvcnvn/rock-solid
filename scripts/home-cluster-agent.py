#!/usr/bin/env python3
"""What scripts/home-cluster.py runs on each machine of its cluster: an agent, inside a capped systemd scope and
a mount namespace of its own, which starts the daemons and the workloads and answers the controller over a Unix
socket reached through ssh, so it lives on when the link drops; and the workloads themselves.
"""
import collections, contextlib, hashlib, json, math, mmap, os, re, shlex, shutil, signal, socket, subprocess, sys, threading, time

# What a tool says of wrong bytes, which nothing excuses.
WRONG = re.compile(r"bad data|size error|mismatch|corrupt|garbage|inflate|malformed|not a database|failed verification", re.I)


def uptime():
    """Seconds since this machine started, asleep or awake; macOS, where only the test runs, has another start."""
    return time.clock_gettime(getattr(time, "CLOCK_BOOTTIME", time.CLOCK_MONOTONIC))


# ---- the agent ----

class Agent:
    def __init__(self, conf):
        self.conf, self.dir = conf, conf["dir"]
        self.procs, self.argv, self.lock, self.heard = {}, {}, threading.Lock(), time.monotonic()

    def start(self, name, argv, env=None):
        with self.lock:
            if name in self.procs and self.procs[name].poll() is None:
                return {}
            with open(f"{self.dir}/logs/{name}.log", "ab") as log:
                self.procs[name] = subprocess.Popen(argv, stdin=subprocess.DEVNULL, stdout=log, stderr=log, cwd=self.dir,
                                                    start_new_session=True, env={**os.environ, "HOME": self.dir, **(env or {})})
            self.argv[name] = argv
        return {}

    def send(self, sig, names):
        for p in [self.procs[n] for n in names if n in self.procs]:
            if p.poll() is None:
                with contextlib.suppress(ProcessLookupError, PermissionError):  # it ended just now; macOS gives the second
                    os.killpg(p.pid, sig)

    def signal(self, sig, names=None):
        names = names or list(self.procs)
        self.send(sig, names)
        if sig == signal.SIGKILL:
            for p in [self.procs[n] for n in names if n in self.procs]:
                p.wait(30)  # start takes a process not reaped yet for one that runs
        return {}

    def restart(self, name):
        return self.start(name, self.argv[name])

    def stop(self, names, seconds=30):
        self.signal(signal.SIGTERM, names)
        end = time.monotonic() + seconds
        for n in names:
            try:
                self.procs[n].wait(max(0.1, end - time.monotonic()))
            except subprocess.TimeoutExpired:
                self.signal(signal.SIGKILL, [n])
            except KeyError:
                pass
        return {}

    def look(self, offsets):
        """Each process's exit code, null while it runs, and every workload log's new lines and age."""
        out = {"procs": {n: p.poll() for n, p in self.procs.items()}, "logs": {}}
        for n, off in offsets.items():
            path = f"{self.dir}/logs/{n}.log"
            try:
                with open(path, "rb") as f:
                    f.seek(off)
                    text = f.read(1 << 18)
                text = text[:text.rfind(b"\n") + 1]
                seen = [os.path.getmtime(p) for p in (path, f"{self.dir}/{n}.hist", f"{self.dir}/{n}.acked") if os.path.exists(p)]
                out["logs"][n] = {"text": text.decode(errors="replace"), "end": off + len(text), "age": time.time() - max(seen)}
            except OSError:
                pass
        return out

    def sh(self, script, timeout=60):
        p = subprocess.Popen(["bash", "-c", script], stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, cwd=self.dir,
                             start_new_session=True, env={**os.environ, "HOME": self.dir, "PATH": f"{self.dir}/bin:{os.environ['PATH']}"})
        try:
            out, _ = p.communicate(timeout=timeout)
            return {"rc": p.returncode, "out": out.decode(errors="replace")[-200000:]}
        except subprocess.TimeoutExpired:
            os.killpg(p.pid, signal.SIGKILL)
            return {"rc": 124, "out": f"no end after {timeout} s"}

    def cgroup(self):
        with open("/proc/self/cgroup") as f:
            return "/sys/fs/cgroup" + f.read().split("::")[1].strip()

    def caps(self):
        """What the scope caps, "max" for nothing: a user's own systemd may lack the cpu controller, and says nothing. Then the
        agent and all it starts keep to as many of the cpus."""
        got = {}
        for k in ("cpu", "memory"):
            try:
                with open(f"{self.cgroup()}/{k}.max") as f:
                    got[k] = f.read().split()[0]
            except OSError:
                got[k] = "max"
        if got["cpu"] == "max":
            for t in os.listdir("/proc/self/task"):  # each thread has its own, and what it starts inherits it
                with contextlib.suppress(ProcessLookupError):
                    os.sched_setaffinity(int(t), sorted(os.sched_getaffinity(0))[:math.ceil(self.conf["cpu"])])
        return got

    def slow(self, iops):
        """Caps this machine's cgroup to iops reads and writes a second on the disk's device, 0 for no cap."""
        val = f"{self.dir} {iops}" if iops else ""
        r = self.sh(f"systemctl set-property --runtime {self.conf['unit']} {shlex.quote('IOReadIOPSMax=' + val)} {shlex.quote('IOWriteIOPSMax=' + val)}")
        if iops and r["rc"] == 0:
            try:
                r["rc"] = 0 if f"wiops={iops}" in open(f"{self.cgroup()}/io.max").read() else 1
            except OSError as e:
                r = {"rc": 1, "out": str(e)}
        return r

    def quit(self, why="it was told to end"):
        """Ends the daemons whatever becomes of the loads: one that waits for the mount cannot be killed before the daemon
        it waits for is gone, so nothing here waits for a load."""
        threading.Timer(60, self.die).start()
        try:
            with contextlib.suppress(OSError):  # the disk may be full
                print(f"stopping: {why}", flush=True)
                with open(f"{self.dir}/ended", "w") as f:
                    f.write(why)
            self.send(signal.SIGCONT, list(self.procs))
            self.send(signal.SIGKILL, [n for n in self.procs if n.startswith("w-")])
            self.stop([n for n in self.procs if not n.startswith("w-")], 10)
        finally:
            self.send(signal.SIGKILL, list(self.procs))
            threading.Timer(0.5, self.die).start()
        return {}

    def die(self):
        """Ends all that is left in the scope, this process too; its mounts go with the mount namespace."""
        with contextlib.suppress(OSError, IndexError):
            if (cg := self.cgroup()).endswith("/" + self.conf["unit"]):
                with open(f"{cg}/cgroup.kill", "w") as f:
                    f.write("1")
        os._exit(0)

    def serve(self):
        s = socket.socket(socket.AF_UNIX)
        os.umask(0o177)  # whoever may write to the socket runs commands as this agent
        s.bind(f"{self.dir}/agent.sock")
        os.umask(0o022)
        if os.getuid() != (owner := os.stat(self.dir)).st_uid:  # as root
            os.chown(f"{self.dir}/agent.sock", owner.st_uid, owner.st_gid)
        s.listen(8)
        for f in (self.watch, self.room):
            threading.Thread(target=f, daemon=True).start()
        try:
            while True:
                c, _ = s.accept()
                threading.Thread(target=self.talk, args=(c,), daemon=True).start()
        finally:
            self.quit("the agent failed")

    def watch(self):
        while uptime() < self.conf["until"] and time.monotonic() < self.heard + self.conf["dead_man"]:
            time.sleep(min(5, self.conf["dead_man"] / 4))
        self.quit("the run's latest end has come" if uptime() >= self.conf["until"] else f"no controller for {self.conf['dead_man'] / 60:.0f} min")

    def room(self):
        """Stops everything before a disk is full. A thread of its own: a file system that hangs must not hold the watch."""
        while True:
            for path, gb in self.conf["floors"].items():
                with contextlib.suppress(OSError):
                    v = os.statvfs(path)
                    if v.f_bavail * v.f_frsize < gb << 30:
                        return self.quit(f"less than {gb} GB are free on {path}")
            time.sleep(5)

    def talk(self, c):
        lock = threading.Lock()

        def answer(q, r):
            with lock:
                try:
                    c.sendall((json.dumps({"id": q["id"], **r}) + "\n").encode())
                except OSError:
                    pass

        def work(q):
            try:
                r = getattr(self, q["do"])(**q.get("args", {}))
            except Exception as e:  # noqa: BLE001 - an agent that dies on one request takes the run with it
                r = {"error": repr(e)}
            answer(q, r)
        for line in c.makefile("rb"):
            raw = time.clock_gettime_ns(time.CLOCK_MONOTONIC_RAW)
            q = json.loads(line)
            self.heard = time.monotonic()
            if q["do"] == "ping":
                answer(q, {"raw": raw})
            else:
                threading.Thread(target=work, args=(q,), daemon=True).start()


def link(path):
    """Joins stdin and stdout to the agent's socket, for the controller at the other end of ssh."""
    s = socket.socket(socket.AF_UNIX)
    try:
        s.connect(path)
    except OSError as e:
        try:
            with open(f"{os.path.dirname(path)}/ended") as f:
                why = f.read()
        except OSError:
            why = f"{e}: the machine started again, or something ended it"
        return print(json.dumps({"dead": why}), flush=True)

    def up():
        while data := os.read(0, 65536):
            s.sendall(data)
        os._exit(0)
    threading.Thread(target=up, daemon=True).start()
    while data := s.recv(65536):
        while data:
            data = data[os.write(1, data):]


# ---- the workloads, each a process of the agent's: it prints "ok ..." a round, "<Unix time it
# began> ..." for a call or tool that failed, and "BAD ..." for wrong bytes ----

def sha(path, direct=False):
    """The file's SHA-256; direct reads go past the kernel's cache, to the storage nodes."""
    h = hashlib.sha256()
    if not direct:
        with open(path, "rb") as f:
            while b := f.read(1 << 20):
                h.update(b)
        return h.hexdigest()
    fd, buf = os.open(path, os.O_RDONLY | os.O_DIRECT), mmap.mmap(-1, 1 << 20)
    try:
        off = 0
        while n := os.preadv(fd, [buf], off):
            h.update(memoryview(buf)[:n])
            off += n
            if n % 4096:
                break
        return h.hexdigest()
    finally:
        os.close(fd)


def tree(top, direct=False):
    """A digest of every name, size, mode and byte under top, and how many files it read."""
    h, files = hashlib.sha256(), 0
    for d, ds, fs in os.walk(top, onerror=lambda e: (_ for _ in ()).throw(e)):
        ds.sort()
        for n in sorted(ds + fs):
            p = os.path.join(d, n)
            st = os.lstat(p)
            line = f"{os.path.relpath(p, top)} {st.st_mode:o} {st.st_nlink}"
            if os.path.islink(p):
                line += " " + os.readlink(p)
            elif n in fs:
                files += 1
                line += f" {st.st_size} {sha(p, direct)}"
            h.update((line + "\n").encode())
    return h.hexdigest(), files


def rounds(stop, once):
    i = 0
    while not os.path.exists(stop):
        i, began = i + 1, int(time.time())
        try:
            print("ok", i, once(i), flush=True)
        except subprocess.CalledProcessError as e:
            said = (e.output or b"").decode(errors="replace")
            if len(said) >= 3000:  # what it says of wrong bytes is never cut
                said = " ... ".join((said[:1500], "\n".join(l for l in said.splitlines() if WRONG.search(l))[:1500], said[-1500:]))
            print(began, f"round {i}: {shlex.join(map(str, e.cmd))[:120]} exits {e.returncode}: {said!r}", flush=True)
        except OSError as e:
            print(began, f"round {i}: {e}", flush=True)
        time.sleep(1)


def tool(*cmd, **kw):
    return subprocess.run(cmd, check=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, **kw).stdout


def build(go, src, to, cache, home):
    """Builds a command that needs only the standard library, so no machine needs downloaded modules, and nothing comes from the network."""
    tool(go, "build", "-p", "1", "-o", to, "./tools/fleet", cwd=src,
         env={**os.environ, "GOCACHE": cache, "GOPATH": f"{home}/go", "GOFLAGS": "-buildvcs=false", "GOPROXY": "off", "GOTOOLCHAIN": "local"})


def trybuild(go, home):
    """Whether this machine can build at all, on its own disk: a load that cannot is no finding."""
    here = os.getcwd()
    try:
        tool("git", "clone", "-q", "src.bundle", "try-src")
        build(go, f"{here}/try-src", f"{here}/try-out", f"{here}/try-cache", home)
    except subprocess.CalledProcessError as e:
        sys.exit(e.output.decode(errors="replace")[-300:])
    finally:
        tool("rm", "-rf", "try-src", "try-out", "try-cache")


def work_git(d, me, stop, home):
    """A clone of the project's tree from a bundle, its fsck, and a build in it with Go's cache on the mount too."""
    go = os.environ.get("RS_HOME_GO")

    def once(i):
        top = f"{d}/git-{me}-{i}"
        try:
            tool("git", "clone", "-q", "src.bundle", f"{top}/src")
            tool("git", "-C", f"{top}/src", "fsck", "--strict")
            if left := tool("git", "-C", f"{top}/src", "status", "--porcelain"):
                print("BAD a fresh clone differs from its commit:", left[:300], flush=True)
            if go:
                build(go, f"{top}/src", f"{top}/out", f"{top}/cache", home)
        finally:
            shutil.rmtree(top, ignore_errors=i % 2 == 1)
        return "clone and fsck" + (" and build" if go else "")
    rounds(stop, once)


def work_rsync(d, me, stop, _):
    if not os.path.isdir("src-plain"):
        tool("git", "clone", "-q", "src.bundle", "src-plain")

    def once(i):
        top = f"{d}/rsync-{me}"
        tool("rsync", "-a", "--delete", "--exclude=.git", "src-plain/", f"{top}/")
        if left := tool("rsync", "-anc", "--delete", "--exclude=.git", "--itemize-changes", "src-plain/", f"{top}/"):
            print("BAD rsync's copy reads back different:", left[:300], flush=True)
        if i % 3 == 0:
            shutil.rmtree(top)
        return "copied and compared"
    rounds(stop, once)


def work_small(d, me, stop, _):
    """Directories of 300 small files, the newest 20 rounds kept; a file fsynced and closed is acknowledged in small.acked."""
    acked = open("w-small.acked", "a", buffering=1)
    # The acknowledgement of a removal goes first: a directory half removed is owed to nobody.
    kept = collections.deque()

    def once(i):
        top = f"{d}/small-{me}-{i}"
        os.makedirs(top)
        kept.append(top)
        for k in range(300):
            data = hashlib.sha256(f"{me} {i} {k}".encode()).digest() * (1 + (i * 7 + k) % 250)
            with open(f"{top}/tmp", "wb") as f:
                f.write(data)
                f.flush()
                os.fsync(f.fileno())
            os.rename(f"{top}/tmp", f"{top}/{k}")
            acked.write(f"+ {os.path.relpath(top, d)}/{k} {hashlib.sha256(data).hexdigest()}\n")
        if len(kept) > 20:
            old = kept.popleft()
            acked.write(f"- {os.path.relpath(old, d)}\n")
            shutil.rmtree(old)
        return "300 files"
    rounds(stop, once)


def work_sqlite(d, me, stop, _):
    i = 0
    while not os.path.exists(stop):
        i += 1
        # A failed transaction prints "<Unix time it began> ..." itself, and exits 3 or 4.
        rc = subprocess.run([sys.executable, "sqlite.py", "write", f"{d}/db", f"{me}.{i}", "w-sqlite.acked", stop], check=False).returncode
        if rc not in (0, 3, 4):
            print(f"BAD the SQLite writer exits {rc}", flush=True)
        time.sleep(1)


def work_fsx(d, me, stop, _):
    def once(i):
        top = f"{d}/fsx-{me}"
        os.makedirs(top, exist_ok=True)
        os.makedirs("fsxlog", exist_ok=True)
        try:
            tool("bin/fsx", "-q", "-y", "-e", "1", "-c", "40", "-N", "5000", "-S", str(int(time.time())), "-P", "fsxlog", f"{top}/f{i}")
        finally:
            os.unlink(f"{top}/f{i}")
        return "5000 operations"
    rounds(stop, once)


def owed(files):
    """What small.acked files say must be there: path to SHA-256."""
    want = {}
    for f in files:
        for l in open(f):
            w = l.split()
            if not l.endswith("\n"):
                break
            if w[0] == "+":
                want[w[1]] = w[2]
            else:
                want = {p: s for p, s in want.items() if not p.startswith(w[1] + "/")}
    return want


def verify(d, *files):
    want, bad = owed(files), []
    for p, s in want.items():
        try:
            if sha(f"{d}/{p}", True) != s:
                bad.append(f"{p} differs")
        except OSError as e:
            bad.append(f"{p}: {e.strerror}")
    print(f"{len(want)} acknowledged files read back, {len(bad)} wrong {bad[:5]}")
    sys.exit(bool(bad))


def main():
    what, rest = sys.argv[1], sys.argv[2:]
    if what == "agent":
        os.umask(0o022)
        conf = json.load(open(rest[0]))
        os.chdir(conf["dir"])
        return Agent(conf).serve()
    if what == "tree":
        return print(*tree(rest[0], True))
    return {"link": link, "verify": verify, "trybuild": trybuild, "work": lambda n, *a: globals()[f"work_{n}"](*a)}[what](*rest)


if __name__ == "__main__":
    main()
