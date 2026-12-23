#!/usr/bin/env python3
"""The program behind scripts/home-cluster.sh, whose head comment says how to use it.

The controller runs where the script is started. On each machine it starts this same file as an
agent, inside a capped systemd scope and a mount namespace of its own: the agent starts the daemons
and the workloads and answers the controller over a Unix socket, reached through ssh, so it lives on
when the link drops. The machines' daemons reach each other over ssh tunnels through the controller,
or, all on this machine, over a bridge between network namespaces.
"""
import argparse, base64, collections, hashlib, json, mmap, os, random, re, shlex, shutil, signal, socket, subprocess, sys, threading, time

HERE = os.path.dirname(os.path.abspath(__file__))
FOLDER = "rs-home-cluster"  # on every machine, under the home directory: all a run leaves there
BASE = os.environ.get("RS_HOME_BASE") or os.path.expanduser("~/.cache/rock-solid/home-cluster")
HEAL, FLAP, HANG, GRACE = 300, 600, 300, 60  # seconds: to be healthy again; more while damped; a workload silent; errors after a heal
# Past a machine's base: the voter, the storage node's own loop and its disk's, one port on, and the admin ports.
PORTS = VOTER, NODE, _, VOTER_ADMIN, NODE_ADMIN, CLIENT_ADMIN = 0, 10, 11, 50, 51, 52
USER_TIMEOUT = 10  # after which the daemons' TCP gives up on a peer that answers nothing (internal/driver/tcp)
DEAD_MAN = 1800  # an agent that heard no controller this long stops its daemons
EIO_KINDS = ("kill-client", "cut", "pause", "gone")  # faults that may fail calls on their own machine's mount


# ---- the agent ----

class Agent:
    def __init__(self, conf):
        self.conf, self.dir = conf, conf["dir"]
        self.procs, self.argv, self.lock, self.heard = {}, {}, threading.Lock(), time.monotonic()
        self.ends = time.monotonic() + conf["max_seconds"]

    def start(self, name, argv, env=None):
        with self.lock:
            if name in self.procs and self.procs[name].poll() is None:
                return {}
            with open(f"{self.dir}/logs/{name}.log", "ab") as log:
                self.procs[name] = subprocess.Popen(argv, stdin=subprocess.DEVNULL, stdout=log, stderr=log, cwd=self.dir,
                                                    start_new_session=True, env={**os.environ, "HOME": self.dir, **(env or {})})
            self.argv[name] = argv
        return {}

    def signal(self, sig, names=None):
        for n in names or list(self.procs):
            p = self.procs.get(n)
            if p and p.poll() is None:
                try:
                    os.killpg(p.pid, sig)
                except ProcessLookupError:
                    pass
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

    def slow(self, iops):
        """Caps this machine's cgroup to iops reads and writes a second on the disk's device, 0 for no cap."""
        val = f"{self.dir} {iops}" if iops else ""
        r = self.sh(f"systemctl set-property --runtime {self.conf['unit']} {shlex.quote('IOReadIOPSMax=' + val)} {shlex.quote('IOWriteIOPSMax=' + val)}")
        if iops and r["rc"] == 0:
            cg = open("/proc/self/cgroup").read().split("::")[1].strip()
            try:
                r["rc"] = 0 if f"wiops={iops}" in open(f"/sys/fs/cgroup{cg}/io.max").read() else 1
            except OSError as e:
                r = {"rc": 1, "out": str(e)}
        return r

    def quit(self, wipe):
        self.signal(signal.SIGCONT)
        self.signal(signal.SIGKILL, [n for n in self.procs if n.startswith("w-")])
        self.stop([n for n in self.procs if not n.startswith("w-")], 10)
        table = "/proc/self/mountinfo"
        mounts = [l.split()[4] for l in open(table) if l.split()[4].startswith(self.dir + "/")] if os.path.exists(table) else []
        for m in mounts:
            subprocess.run(["umount", "-l", m], check=False)
        if wipe:
            for e in os.listdir(self.dir):
                p = f"{self.dir}/{e}"
                shutil.rmtree(p, ignore_errors=True) if os.path.isdir(p) and not os.path.islink(p) else os.unlink(p)
        threading.Timer(0.5, os._exit, [0]).start()
        return {}

    def serve(self):
        path = f"{self.dir}/agent.sock"
        s = socket.socket(socket.AF_UNIX)
        s.bind(path)
        os.chmod(path, 0o666)
        s.listen(8)
        threading.Thread(target=self.watch, daemon=True).start()
        while True:
            c, _ = s.accept()
            threading.Thread(target=self.talk, args=(c,), daemon=True).start()

    def watch(self):
        while time.monotonic() < min(self.ends, self.heard + DEAD_MAN):
            time.sleep(5)
        print("the controller is gone, or the run is past its longest time: stopping", flush=True)
        self.quit(False)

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
    s.connect(path)

    def up():
        while data := os.read(0, 65536):
            s.sendall(data)
        os._exit(0)
    threading.Thread(target=up, daemon=True).start()
    while data := s.recv(65536):
        while data:
            data = data[os.write(1, data):]


# ---- the workloads, each a process of the agent's: it prints "ok ..." a round, "<Unix time it
# began> ..." for a call or tool that failed, and "BAD ..." for wrong bytes, which no fault excuses ----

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
            print(began, f"round {i}: {shlex.join(map(str, e.cmd))[:120]} exits {e.returncode}: {(e.output or b'').decode(errors='replace')[-300:]!r}", flush=True)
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


# The database and its journal, as this kernel caches them and as the storage nodes hold them: sh -c SQLITE_COPY sh DIR NAME.
SQLITE_COPY = """for f in "$1"/db*; do b=logs/sqlite-$2-${f##*/}; cp "$f" "$b.cached"; dd if="$f" of="$b.direct" iflag=direct bs=1M 2>/dev/null; done
sha256sum logs/sqlite-$2-*"""


def work_sqlite(d, me, stop, _):
    i = 0
    while not os.path.exists(stop):
        i += 1
        # A failed transaction prints "<Unix time it began> ..." itself, and exits 3 or 4.
        rc = subprocess.run([sys.executable, "sqlite.py", "write", f"{d}/db", f"{me}.{i}", "w-sqlite.acked", stop], check=False).returncode
        if rc not in (0, 3, 4):
            # Diagnosis: a writer that wakes from a pause can read a malformed database. Is it the file, or what this kernel caches?
            subprocess.run(["sh", "-c", SQLITE_COPY, "sh", d, f"{me}-{i}-first"], check=False)  # before a check rolls the journal back
            print(f"SQLITE the writer exits {rc}", flush=True)
            for n in range(4):
                time.sleep((0, 5, 20, 30)[n])
                if n == 3:
                    subprocess.run(["sh", "-c", "echo 3 >/proc/sys/vm/drop_caches"], check=False)
                c = subprocess.run([sys.executable, "sqlite.py", "check", f"{d}/db"], stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True, check=False)
                print(f"SQLITE check {n}{', caches dropped' if n == 3 else ''}: exit {c.returncode}: {(c.stdout.strip().splitlines() or [''])[-1][:300]}", flush=True)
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


# ---- the controller ----

class Down(Exception):
    """The machine's agent did not answer."""


class Failed(Exception):
    pass


def out(*cmd, timeout=60, **kw):
    return subprocess.run(cmd, stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=timeout, text=True, **kw)


def dev(expr):
    """What a line of bash prints with scripts/dev/env.sh loaded, where the machines' addresses are."""
    r = out("bash", "-c", f'. "{HERE}/dev/env.sh"; {expr}')
    return r.stdout.strip()


class Machine:
    def __init__(self, i, name, run):
        self.i, self.name, self.run = i, name, run
        self.local = name == "local"
        if self.local:
            self.name, self.ssh, self.home = f"m{i}", None, run.dir
            self.dir, self.addr = f"{run.dir}/{self.name}", f"10.77.1.{i}"
        else:
            self.reach = dev(f"dev_machine {name} reach")
            host = dev(f"dev_host {name}")
            if not host or self.reach == "self":
                raise Failed(f"{name} is no machine of scripts/dev/machines with an address in dev-hosts")
            # Lima's config shares one connection: a cut must stop only the tunnel, so nothing shares here.
            self.ssh = [*dev(f"dev_ssh_to {name}").split(), "-o", "ControlMaster=no", "-o", "ControlPath=none", "-o", "BatchMode=yes",
                        "-o", "ConnectTimeout=10", "-o", "ServerAliveInterval=5", "-o", "ServerAliveCountMax=6", host]
            self.addr = "127.0.0.1"
        self.base = 21000 + 100 * i
        self.waits, self.n, self.io, self.link = {}, 0, threading.Lock(), None
        self.heard, self.tunnel, self.cut, self.mount, self.offsets = time.monotonic(), None, False, False, {}
        self.broken, self.gone, self.resting, self.pushed = False, 0.0, (), set()
        self.last = {}

    def port(self, k):
        return f"{self.addr}:{self.base + k}"

    def shell(self, script, timeout=60, stdin=None):
        cmd = ["bash", "-c", script] if self.local else [*self.ssh, script]
        return subprocess.run(cmd, stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=timeout, **({"input": stdin} if stdin is not None else {"stdin": subprocess.DEVNULL}))

    def text(self, script, timeout=60):
        r = self.shell(script, timeout)
        if r.returncode:
            raise Failed(f"{self.name}: {(r.stderr or r.stdout).decode(errors='replace').strip()[-400:]}")
        return r.stdout.decode().strip()

    # The link: requests by id over one ssh, its reader a thread that connects again until the run ends.
    def connect(self):
        threading.Thread(target=self.reader, daemon=True).start()

    def reader(self):
        cmd = f"python3 {shlex.quote(self.dir)}/home-cluster.py link {shlex.quote(self.dir)}/agent.sock"
        while not self.run.over:
            with open(f"{self.run.dir}/link-{self.name}.log", "ab") as log:
                self.link = subprocess.Popen(["bash", "-c", cmd] if self.local else [*self.ssh, cmd], stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=log, bufsize=0)
            for line in self.link.stdout:
                at = time.clock_gettime_ns(time.CLOCK_MONOTONIC_RAW)
                r = json.loads(line)
                self.heard = time.monotonic()
                w = self.waits.pop(r["id"], None)
                if w:
                    w[1] = {**r, "at": at}
                    w[0].set()
            self.link.wait()
            for k in list(self.waits):
                w = self.waits.pop(k, None)
                if w:
                    w[0].set()
            time.sleep(2)

    def ask(self, do, wait=60, **args):
        """One request; Down when the link drops or no answer comes within wait seconds."""
        w = [threading.Event(), None]
        with self.io:
            self.n += 1
            k = self.n
            self.waits[k] = w
            sent = time.clock_gettime_ns(time.CLOCK_MONOTONIC_RAW)
            try:
                self.link.stdin.write((json.dumps({"id": k, "do": do, "args": args}) + "\n").encode())
            except (OSError, AttributeError, ValueError):
                self.waits.pop(k, None)
                raise Down(self.name) from None
        if not w[0].wait(wait) or w[1] is None:
            self.waits.pop(k, None)
            raise Down(self.name)
        if "error" in w[1]:
            raise Failed(f"{self.name}: {do}: {w[1]['error']}")
        return {**w[1], "sent": sent}

    def sure(self, do, wait=60, **args):
        """ask, again until the machine answers: for requests that do no harm twice."""
        while True:
            try:
                return self.ask(do, wait, **args)
            except Down:
                if self.run.stopping():
                    raise
                time.sleep(2)

    def sh(self, script, timeout=60):
        return self.sure("sh", timeout + 15, script=script, timeout=timeout)

    def clock(self):
        """A round trip a second, the run long, over the link and not the tunnel, so a cut does not stop it."""
        with open(f"{self.run.dir}/{self.name}.clock", "w", buffering=1) as f:
            f.write(f"# {time.clock_gettime_ns(time.CLOCK_MONOTONIC_RAW)} {time.time_ns()}\n")
            while not self.run.over:
                try:
                    r = self.ask("ping", 10)
                    f.write(f"{r['sent']} {r['raw']} {r['at']}\n")
                except (Down, Failed):
                    pass
                time.sleep(1)

    # The tunnel: this machine's ports on the controller's loopback at port + 1000, the others' ports on its own.
    def hold_tunnel(self):
        ports = lambda m: [m.base + k for k in PORTS]
        fwd = [a for p in ports(self) for a in ("-L", f"127.0.0.1:{p + 1000}:127.0.0.1:{p}")]
        fwd += [a for m in self.run.ms if m is not self for p in ports(m) for a in ("-R", f"127.0.0.1:{p}:127.0.0.1:{p + 1000}")]
        d = shlex.quote(self.dir)
        # A dropped connection's sshd may hold the ports until its TCP gives up: it is ended first, by the pid it left.
        cmd = f"p=$(cat {d}/tunnel.pid 2>/dev/null); [ -z \"$p\" ] || [ $p = $PPID ] || kill $p 2>/dev/null; echo $PPID >{d}/tunnel.pid; echo up; exec cat"
        clear = f"p=$(cat {d}/tunnel.pid 2>/dev/null); [ -z \"$p\" ] || kill $p 2>/dev/null; true"
        while not self.run.over:
            if self.cut:
                time.sleep(0.5)
                continue
            try:
                self.shell(clear, 30)
            except subprocess.TimeoutExpired:
                continue
            self.broken = False
            with open(f"{self.run.dir}/tunnel-{self.name}.log", "ab") as log:
                self.tunnel = subprocess.Popen([self.ssh[0], "-o", "ExitOnForwardFailure=yes", "-o", "ServerAliveInterval=2", "-o", f"ServerAliveCountMax={USER_TIMEOUT // 2}", *fwd, *self.ssh[1:], cmd], stdin=subprocess.PIPE, stdout=log, stderr=log)
            began = time.time()
            self.tunnel.wait()
            if not self.run.over and not self.cut and not self.broken:
                self.run.log(f"the tunnel to {self.name} ended after {time.time() - began:.0f} s; connecting again")
                self.run.outage(self, time.time() - 30, time.time() + 5)
                time.sleep(3)

    def set_cut(self, on):
        self.cut = on
        if self.local:
            self.run.ip("-n", self.run.ns + "-hub", "link", "set", f"p{self.i}", "down" if on else "up")
        elif self.tunnel and self.tunnel.poll() is None:
            # Silent at first, as a dead link. A daemon's TCP ends such a connection after USER_TIMEOUT, but here it
            # ends at an sshd beside it that still answers, so the tunnel's own end must stand for that.
            self.tunnel.send_signal(signal.SIGSTOP if on else signal.SIGCONT)
            if on:
                threading.Timer(USER_TIMEOUT, self.end_tunnel, [self.tunnel]).start()

    def end_tunnel(self, t):
        if self.cut and t is self.tunnel:
            self.broken = True
            t.kill()


PROBE = r'''
d=%s; echo "arch $(uname -m)"; echo "home $HOME"; echo "kernel $(uname -r)"
if [ "$(id -u)" = 0 ] || sudo -n true 2>/dev/null; then echo "priv root"
elif unshare -Urm true 2>/dev/null; then echo "priv userns"; else echo "priv none"; fi
echo "linger $(loginctl show-user "$(id -un)" -p Linger --value 2>/dev/null || echo no)"
[ -w /dev/fuse ] && echo "fuse yes" || echo "fuse no"
echo "uring $(cat /proc/sys/kernel/io_uring_disabled 2>/dev/null || echo 9)"
echo "free $(($(df --output=avail -k "$HOME" | tail -1) >> 20))"
echo "avail $(($(sed -n 's/^MemAvailable: *\([0-9]*\).*/\1/p' /proc/meminfo) >> 10))"
[ -e "$d" ] && echo "left yes" || echo "left no"
[ -x ~/runs/res ] || [ -f ~/runs/res ] && echo "res yes" || echo "res no"
systemctl cat work.slice >/dev/null 2>&1 && echo "slice work-home.slice" || echo "slice home.slice"
f=${RS_POSIX_SRC:-$HOME/.cache/rock-solid/posix}/xfstests/ltp/fsx; [ -x "$f" ] && echo "fsx $f" || echo "fsx -"
g=$(ls -d ~/sdk/go*/bin/go 2>/dev/null | sort -V | tail -1); echo "go ${g:-$(command -v go || echo -)}"
echo "taken $(python3 -c '
import socket, sys
t = []
for p in map(int, sys.argv[1:]):
    s = socket.socket()
    s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    try:
        s.bind(("127.0.0.1", p))
    except OSError:
        t.append(str(p))
    s.close()
print(*t or "-")' %s)"
for t in python3 git rsync systemd-run unshare ip; do p=$(command -v $t); echo "$t ${p:--}"; done
'''


class Run:
    def __init__(self, a):
        self.a, self.over, self.faults, self.problem, self.unbuilt, self.sqlite = a, False, [], None, [], None
        self.phase, self.began, self.alarms, self.expected, self.oks = "starting", time.time(), [], collections.Counter(), collections.Counter()
        self.lock = threading.Lock()
        self.dir = f"{BASE}/run.{time.strftime('%Y%m%d-%H%M%S')}"
        os.makedirs(self.dir)
        self.ns = "rs-hc" + hashlib.sha256(self.dir.encode()).hexdigest()[:6]
        self.ms, self.kids, self.warned, self.slowable = [], [], set(), []
        self.ms = [Machine(i + 1, n, self) for i, n in enumerate(a.hosts.split())]
        names = [m.name for m in self.ms]
        if len(names) < 3 or len(set(names)) != len(names) or len({m.local for m in self.ms}) != 1 or len(names) > 7:
            raise Failed("--hosts takes three to seven different machines, or local as often")

    def log(self, *words):
        line = f"{time.strftime('%F %T')} {' '.join(map(str, words))}"
        print(line, flush=True)
        with open(f"{self.dir}/run.log", "a") as f:
            f.write(line + "\n")

    def state(self, phase=None):
        self.phase = phase or self.phase
        now = time.monotonic()
        s = {"pid": os.getpid(), "phase": self.phase, "began": self.began, "at": time.time(), "suite": self.a.suite, "hosts": self.a.hosts, "ns": self.ns,
             "ends": getattr(self, "ends", None), "faults": self.faults, "alarms": self.alarms, "ok": self.oks, "expected": self.expected,
             "machines": {m.name: {"silent": round(now - m.heard), "mount": m.mount, "work": m.last} for m in self.ms}}
        with open(f"{self.dir}/state.tmp", "w") as f:
            json.dump(s, f, indent=1)
        os.replace(f"{self.dir}/state.tmp", f"{self.dir}/state.json")

    def stopping(self):
        return self.over or os.path.exists(f"{self.dir}/stop")

    def sleep(self, seconds):
        end = time.monotonic() + seconds
        while time.monotonic() < end and not self.stopping() and not self.problem:
            time.sleep(min(1, max(0, end - time.monotonic())))

    def fail(self, why):
        with self.lock:
            if not self.problem:
                self.problem = why
                self.log("FAILED:", why)

    def ip(self, *args):
        r = out("sudo", "-n", "ip", *args)
        if r.returncode:
            raise Failed(f"ip {' '.join(args)}: {r.stderr.strip()}")

    # What a machine has, and what it lacks for a run.
    def probe(self, m):
        try:
            # Every machine's ports: the tunnels put the others' here. In WSL's mirrored network Windows' count too.
            ports = "" if m.local else " ".join(str(x.base + k) for x in self.ms for k in PORTS)
            r = m.shell(PROBE % (shlex.quote(m.dir) if m.local else f"$HOME/{FOLDER}", ports), 40)
        except subprocess.TimeoutExpired:
            r = None
        if r is None or b"\nslice " not in r.stdout:
            return ["it does not answer" + (f": {r.stderr.decode(errors='replace').strip()[-200:]}" if r else "")]
        h = m.has = dict(l.split(" ", 1) for l in r.stdout.decode().splitlines() if " " in l)
        if not m.local:
            m.home, m.dir = h["home"], f"{h['home']}/{FOLDER}"
        m.can_mount = h["priv"] != "none" and h["fuse"] == "yes"
        need, lacks = self.a.disk_gb + self.a.spare_gb, []
        if m.local and h["priv"] != "root":
            lacks.append("several nodes on one machine need sudo without a password, for their network namespaces")
        if h["uring"] == "9" or h["uring"] == "2" or h["uring"] == "1" and h["priv"] != "root":
            lacks.append("io_uring is off (kernel.io_uring_disabled)")
        if int(h["free"]) < need * (len(self.ms) if m.local else 1):
            lacks.append(f"{h['free']} GB free, {need} wanted a node")
        if h["taken"] != "-":
            lacks.append(f"ports {h['taken']} are taken on 127.0.0.1")
        if h["left"] == "yes":
            lacks.append(f"an earlier run left {m.dir}: scripts/home-cluster.sh down")
        lacks += [f"no {t}" for t in ("python3", "systemd-run", "unshare") if h[t] == "-"]
        return lacks

    def check(self):
        """One table of what each machine can do; false when one cannot take part."""
        good, seen = True, {}
        ts = [threading.Thread(target=lambda m=m: seen.__setitem__(m.name, self.probe(m))) for m in self.ms]
        [t.start() for t in ts], [t.join() for t in ts]
        for m in self.ms:
            lacks = seen[m.name]
            good = good and not lacks
            h = getattr(m, "has", None)
            if h:
                how = {"root": "as root", "userns": "in a user namespace"}.get(h["priv"], "") if m.can_mount else ""
                self.log(f"{m.name}: {h['arch']}, Linux {h['kernel']}, {h['free']} GB disk and {int(h['avail']) / 1024:.1f} GB memory free; "
                         + (f"mounts {how}" if how else "NO MOUNT: storage and voter only (sudo wants a password and user namespaces are refused)")
                         + ("; slow disk" if h["priv"] == "root" else "; no slow disk (needs root)")
                         + "".join(f"; no {t}, its load is left out" for t in ("git", "rsync", "fsx") if h[t] == "-") + ("; no go, its clones are not built" if h["go"] == "-" else ""))
                if h["priv"] != "root" and h["linger"] != "yes":
                    self.log(f"{m.name}: its daemons end if its owner logs out while the link is down (no lingering)")
            for l in lacks:
                self.log(f"{m.name}: CANNOT TAKE PART: {l}")
        if good and sum(m.can_mount for m in self.ms) < 2:
            self.log("fewer than two machines can mount: files shared across machines cannot be tested")
            return False
        return good

    # Bringing it up.
    def build(self):
        self.state("building")
        for goarch in {{"x86_64": "amd64", "aarch64": "arm64"}[m.has["arch"]] for m in self.ms}:
            os.makedirs(f"{self.dir}/bin-{goarch}")
            subprocess.run(["go", "build", "-trimpath", "-o", f"{self.dir}/bin-{goarch}/", "./cmd/rock-solid", "./tools/filehist"], check=True,
                           cwd=f"{HERE}/..", env={**os.environ, "GOOS": "linux", "GOARCH": goarch, "CGO_ENABLED": "0"})
        subprocess.run(["go", "build", "-o", f"{self.dir}/filehist", "./tools/filehist"], check=True, cwd=f"{HERE}/..")
        rev = out("git", "-C", HERE, "rev-parse", "HEAD").stdout.strip()
        self.log(f"build {rev[:9]}, seed {self.a.seed}, in {self.dir}")
        # A repository of one commit, as a shallow clone's bundle cannot be cloned.
        src = f"{self.dir}/src"
        os.makedirs(src)
        subprocess.run(f"git -C {shlex.quote(HERE)}/.. archive HEAD | tar x -C {shlex.quote(src)} && cd {shlex.quote(src)} && git init -q -b main . && git add -Af . && "
                       "git -c user.name=rs -c user.email=rs@localhost -c commit.gpgsign=false -c gc.auto=0 commit -qm src && git bundle create -q ../src.bundle HEAD main",
                       shell=True, check=True, stdout=subprocess.DEVNULL)
        shutil.rmtree(src)

    def book(self, m):
        """A line in the machine's ledger is held by res around the agent; a VM's cpu is booked on this Mac too."""
        if m.local or m.reach != "vm" or not os.path.exists(res := os.path.expanduser("~/.claude/bin/res")):
            return
        mark = f"{self.dir}/booked-{m.name}"
        self.kids.append(subprocess.Popen([res, "run", "--cpu", str(self.a.cpu), "--mem", "0", "--name", f"rock-solid home-cluster in {m.name}", "--",
                                           "sh", "-c", 'touch "$0"; while kill -0 $1 2>/dev/null; do sleep 5; done', mark, str(os.getpid())], stdout=subprocess.DEVNULL))
        self.wait_for(lambda: os.path.exists(mark), 1e9, f"room for {m.name} in this machine's ledger")

    def wait_for(self, ready, seconds, what, every=2):
        end, told = time.monotonic() + seconds, time.monotonic() + 60
        while not ready():
            if self.stopping():
                raise Failed("stopped while waiting for " + what)
            if time.monotonic() > end:
                raise Failed(f"no {what} after {seconds} s")
            if time.monotonic() > told:
                self.log("waiting for", what)
                told = time.monotonic() + 600
            time.sleep(every)

    def install(self, m):
        goarch = {"x86_64": "amd64", "aarch64": "arm64"}[m.has["arch"]]
        unit = f"rs-home-{self.ns[5:]}-{m.name}.scope"
        stage = f"{self.dir}/stage-{m.name}"
        os.makedirs(f"{stage}/bin")
        os.makedirs(f"{stage}/logs")
        for f in (f"{self.dir}/bin-{goarch}/rock-solid", f"{self.dir}/bin-{goarch}/filehist"):
            os.link(f, f"{stage}/bin/{os.path.basename(f)}")
        for f in (f"{HERE}/home-cluster.py", f"{HERE}/sqlite.py", f"{self.dir}/src.bundle"):
            shutil.copy(f, stage)
        longest = self.a.minutes * 60 + 4 * 3600
        with open(f"{stage}/agent.json", "w") as f:
            json.dump({"dir": m.dir, "unit": unit, "max_seconds": longest}, f)
        d = shlex.quote(m.dir)
        tar = subprocess.run(["tar", "--no-xattrs", "-C", stage, "-cz", "."], stdout=subprocess.PIPE, check=True, env={**os.environ, "COPYFILE_DISABLE": "1"}).stdout
        shutil.rmtree(stage)
        r = m.shell(f"mkdir -m 755 {d} && tar -xz -C {d}" + (f" && cp {m.has['fsx']} {d}/bin/fsx" if m.has["fsx"] != "-" else ""), 600, tar)
        if r.returncode:
            raise Failed(f"{m.name}: {r.stderr.decode(errors='replace').strip()[-300:]}")
        root = m.has["priv"] == "root"
        cmd = ["systemd-run", "--quiet", "--scope", f"--unit={unit[:-6]}", "-p", f"MemoryMax={self.a.mem}G", "-p", f"CPUQuota={int(self.a.cpu * 100)}%",
               "-p", "CPUWeight=20", "-p", "IOWeight=20", "-p", f"RuntimeMaxSec={longest + 3600}"]
        cmd = ["sudo", "-n", *cmd, f"--slice={m.has['slice']}"] if root else [cmd[0], "--user", *cmd[1:]]
        cmd.append("--")
        if m.local:
            cmd += ["nsenter", f"--net=/run/netns/{self.ns}-{m.i}"]
        if root:
            cmd += ["unshare", "--mount", "--propagation", "private"]
        elif m.has["priv"] == "userns":
            cmd += ["unshare", "-Urm", "--propagation", "private"]
        cmd += ["env", f"RS_HOME={m.home}", "python3", f"{m.dir}/home-cluster.py", "agent", f"{m.dir}/agent.json"]
        if not m.local and m.has["res"] == "yes":
            # The ledger's capacity is the machine's share less what runs outside it, as boxrun.sh takes it.
            room = dev(f"dev_room {m.name}")
            cmd = ["bash", "-c", room + '\nexec python3 ~/runs/res run --cpu "$0" --mem "$1" --name "rock-solid home-cluster" -- "${@:2}"', str(self.a.cpu), str(self.a.mem), *cmd]
        m.text(f"setsid nohup {shlex.join(cmd)} >{d}/logs/agent.log 2>&1 </dev/null & echo started")
        self.wait_for(lambda: self.agent_up(m), 1e9, f"room for {m.name}'s share in its ledger, or its agent")

    def agent_up(self, m):
        d = shlex.quote(m.dir)
        r = m.shell(f"[ -S {d}/agent.sock ] && echo up || {{ pgrep -f {d}/agent.json >/dev/null || cat {d}/logs/agent.log; }}")
        said = r.stdout.decode(errors="replace").strip()
        if said and said != "up":
            raise Failed(f"{m.name}: its agent ended: {said[-400:]}")
        return said == "up"

    def stale(self):
        """Removes the network namespaces of this folder's runs whose controller died; those of nobody it knows are only named."""
        there = {l.split()[0] for l in out("ip", "netns", "list").stdout.splitlines() if l.startswith("rs-hc")}
        for d in os.listdir(BASE):
            s = run_state(f"{BASE}/{d}")
            if s and d != os.path.basename(self.dir) and not s["alive"]:
                for n in [n for n in there if n.startswith(s["ns"])]:
                    self.ip("netns", "del", n)
                    there.discard(n)
                    self.log(f"removed namespace {n}, left by {d}")
        if there:
            self.log("namespaces of another folder's runs are here, left alone:", *sorted(there))

    def netns(self):
        self.stale()
        self.ip("netns", "add", self.ns + "-hub")
        for a in ("link set lo up", "link add br0 type bridge", "link set br0 up"):
            self.ip("-n", self.ns + "-hub", *a.split())
        for m in self.ms:
            n, h = f"{self.ns}-{m.i}", self.ns + "-hub"
            self.ip("netns", "add", n)
            self.ip("-n", n, "link", "set", "lo", "up")
            self.ip("-n", h, "link", "add", f"p{m.i}", "type", "veth", "peer", "name", "eth0", "netns", n)
            self.ip("-n", h, "link", "set", f"p{m.i}", "master", "br0", "up")
            self.ip("-n", n, "addr", "add", f"{m.addr}/24", "dev", "eth0")
            self.ip("-n", n, "link", "set", "eth0", "up")

    def up(self):
        self.build()
        self.state("placing the agents")
        if self.ms[0].local:
            self.netns()
        for m in self.ms:
            self.book(m)
        for m in self.ms:
            self.install(m)
            m.connect()
            self.wait_for(lambda m=m: m.link is not None, 60, f"link to {m.name}", 0.2)
            m.sure("ping")
            threading.Thread(target=m.clock, daemon=True).start()
            if not m.local:
                threading.Thread(target=m.hold_tunnel, daemon=True).start()
        self.state("starting the daemons")
        ctl = ",".join(f"{m.i}={m.port(VOTER)}" for m in self.ms)
        peers = ",".join(f"{10 + m.i}={m.port(NODE)}" for m in self.ms)
        self.ctl, self.peers = ctl, peers
        self.admins = ",".join(m.port(k) for m in self.ms for k in ((VOTER_ADMIN, NODE_ADMIN, CLIENT_ADMIN) if m.can_mount else (VOTER_ADMIN, NODE_ADMIN)))
        rec = lambda n: ["-recorder", f"logs/rec-{n}", "-recorder-bytes", str(256 << 20)]
        for m in self.ms:
            self.must(m, f"fallocate -l {self.a.disk_gb}G disk && mkdir -p mnt", 300)
            m.sure("start", name="ctl", argv=["bin/rock-solid", "ctl", "-node", str(m.i), "-voters", ctl, "-listen", m.port(VOTER), "-admin", m.port(VOTER_ADMIN), "-disk", "ctl.disk", "-format",
                                             "-disk-bytes", str(512 << 20), *rec("ctl")])
            m.sure("start", name="storage", argv=["bin/rock-solid", "node", "-node", str(10 + m.i), "-ctl", ctl, "-peers", peers, "-listen", m.port(NODE), "-admin", m.port(NODE_ADMIN),
                                                 "-device", "disk", *rec("storage")])
        a = self.ms[0]
        self.wait_for(lambda: a.sh(f"rock-solid pool 1 -ctl {ctl} -preset rep3 -pg-count 32 -timeout 5s >>logs/setup.log 2>&1", 30)["rc"] == 0, 300, "pool of three copies")
        self.must(a, f"rock-solid volume create -pool 1 -size {64 << 30} -ctl {ctl} -peers {peers} -timeout 90s >>logs/setup.log 2>&1 || {{ tail -5 logs/setup.log; false; }}", 120)
        for m in self.ms:
            if m.can_mount:
                m.sure("start", name="holder", argv=["bin/rock-solid", "holder", "-socket", f"{m.dir}/holder.sock"])
                m.sure("start", name="client", argv=["bin/rock-solid", "node", "-node", str(20 + m.i), "-role", "client", "-ctl", ctl, "-peers", peers, "-listen", f"{m.addr}:0",
                                                    "-admin", m.port(CLIENT_ADMIN), "-mount", f"1:{m.dir}/mnt", "-holder", f"{m.dir}/holder.sock", *rec("client")])
        for m in self.ms:
            if m.can_mount:
                self.wait_for(lambda m=m: m.sh("mountpoint -q mnt")["rc"] == 0, 120, f"mount on {m.name}")
                m.mount = True
        self.healthy("the new cluster")
        self.log("the cluster is up and healthy;", ", ".join(f"{m.name}:{m.dir}/mnt" for m in self.ms if m.mount), "are its mounts, in the agents' mount namespaces")

    def must(self, m, script, timeout=60):
        r = m.sh(script, timeout)
        if r["rc"]:
            raise Failed(f"{m.name}: {script[:80]} exits {r['rc']}: {r['out'][-600:]}")
        return r["out"]

    def status(self, *more):
        """status from the first machine no fault holds."""
        for m in self.ms:
            if not any(f["on"] == m.name and f["healed"] is None for f in self.faults):
                try:
                    r = m.ask("sh", 45, script=f"rock-solid status -nodes {self.admins} -kubectl none {' '.join(more)}", timeout=30)
                    return r["rc"], r["out"]
                except Down:
                    continue
        return 5, "no machine answered"

    def healthy(self, what):
        end, damped, began = time.monotonic() + HEAL, False, time.monotonic()
        while True:
            rc, text = self.status()
            with open(f"{self.dir}/status-last.txt", "w") as f:
                f.write(text)
            if rc == 0:
                return time.monotonic() - began
            if self.problem:
                raise Failed(self.problem)
            self.sample(time.monotonic() - began)
            if time.monotonic() > end:
                if damped or not re.search("flap damping holds|within flap_window", text):
                    with open(f"{self.dir}/status-unhealthy.txt", "w") as f:
                        f.write(text + "\n" + self.pressure())
                    raise Failed(f"{what} is not healthy after {time.monotonic() - began:.0f} s: status-unhealthy.txt")
                damped, end = True, end + (120 if self.phase == "checking" else FLAP)
            time.sleep(5)

    def sample(self, after):
        """Diagnosis of stopped PGs: every storage node's own facts and some PGs' views, each 10 s while unhealthy."""
        if after < getattr(self, "sampled", -1) + 10 and after >= getattr(self, "sampled", -1):
            return
        self.sampled = after
        os.makedirs(f"{self.dir}/views", exist_ok=True)
        n = f"rock-solid %s -nodes {self.admins} -kubectl none"
        script = "\n".join(f"echo '==== {c}'; " + n % c for c in ("status", "explain pg 1.0", "explain pg 1.1", "explain pg 1.2", "facts --diff", "facts node-11", "facts node-12", "facts node-13")) + "\necho ==== top; top -c -b -n 1 -d 1 -w 250 | head -20"
        for m in self.ms:
            if not any(f["on"] == m.name and f["healed"] is None for f in self.faults):
                try:
                    text = m.ask("sh", 60, script=script, timeout=50)["out"]
                except (Down, Failed):
                    continue
                with open(f"{self.dir}/views/{time.strftime('%H%M%S')}-{after:.0f}s.txt", "w") as f:
                    f.write(text)
                if self.phase == "checking" and 60 <= after < 80 or 200 <= after < 220:
                    parts = re.split("(?m)^==== ", text)
                    self.log(f"---- unwell for {after:.0f} s\n" + "\n".join("==== " + "\n".join(l[:240] for l in x.splitlines()[:45]) for x in parts if x.startswith(("status", "explain pg 1.0", "explain pg 1.1", "facts --diff", "top"))))
                return

    def pressure(self):
        """What an unwell cluster's status leaves open: a PG's own view, why disks were marked, whether a mount still reads, what the
        storage daemons said last, and how short of cpu and disk each machine's share was, as a starved node misses its heartbeats."""
        said = ""
        for m in self.ms:
            try:
                said += "---- explain pg 1.0\n" + m.ask("sh", 40, timeout=30, script=f"rock-solid explain pg 1.0 -nodes {self.admins} -kubectl none | head -60")["out"]
                break
            except (Down, Failed) as e:
                said += f"---- {m.name}: {e!r}\n"
        for m in self.ms:
            try:
                r = m.ask("sh", 320, timeout=300, script=f"""rock-solid explain disk {m.i} -nodes {self.admins} -kubectl none | grep -v '^raw' | head -25
                    c=/sys/fs/cgroup$(sed -n 's/^0:://p' /proc/self/cgroup); grep -E 'usage_usec|throttled' $c/cpu.stat | tr '\\n' ' '; echo
                    for k in cpu io memory; do echo "$k $(grep some $c/$k.pressure)"; done; uptime
                    [ ! -d mnt/w ] || {{ f=$(timeout 10 find mnt/w -type f -size +0 | head -1); timeout 20 dd if="$f" of=/dev/null iflag=direct bs=4k count=1 2>&1 | tail -1; echo "a direct read of $f: exit ${{PIPESTATUS[0]}}"; }}
                    [ ! -d mnt/w ] || for f in $(timeout 10 find mnt/w -type f -size +0 | shuf -n 6 --random-source=/dev/zero); do timeout 10 dd if="$f" of=/dev/null iflag=direct bs=4k count=1 2>/dev/null; echo "a direct read: exit $?"; done | sort | uniq -c | head -20
                    [ ! -d mnt/w ] || for i in 1 2; do timeout 10 dd if=/dev/zero of=mnt/probe-{m.i}-$i bs=4k count=1 conv=fsync 2>&1 | tail -1; done
                    tail -n 15 logs/storage.log""")
                said += f"---- disk {m.i}, asked on {m.name}\n{r['out']}"
            except (Down, Failed) as e:
                said += f"---- {m.name}: {e!r}\n"
        return said

    # The load.
    def loads(self):
        # fsx takes itself for its file's only writer; hist's turns are the two-node load on the same files.
        names = ["hist", "fsx"] + (["sqlite", "git", "rsync", "small"] if self.a.suite == "night" else [])
        first = next(m for m in self.ms if m.mount)
        self.must(first, "mkdir -p mnt/w" + (" && python3 sqlite.py init mnt/w/db" if "sqlite" in names else ""), 120)
        for m in self.ms:
            if not m.mount:
                continue
            for n in names:
                if n in m.has and m.has[n] == "-":
                    continue
                stop, env = f"{m.dir}/stop", {}
                if n == "git":
                    t = m.sh(f"python3 home-cluster.py trybuild {m.has['go']} {shlex.quote(m.home)}", 900) if m.has["go"] != "-" else {"rc": 1, "out": "no Go"}
                    if t["rc"] == 0:
                        env = {"RS_HOME_GO": m.has["go"]}
                    else:
                        self.unbuilt.append(m.name)
                        self.log(f"{m.name}: cannot build Go here, so its git load only clones: {t['out'].strip()}")
                argv = (["bin/filehist", "run", "-dir", "mnt/w/hist", "-o", "w-hist.hist", "-client", str(m.i), "-stop", stop, "-seed", str(self.a.seed)] if n == "hist"
                        else [sys.executable if m.local else "python3", "home-cluster.py", "work", n, f"{m.dir}/mnt/w", m.name, stop, m.home])
                m.sure("start", name=f"w-{n}", argv=argv, env=env)
                m.offsets[f"w-{n}"] = 0

    def excused(self, m, began, text):
        """Whether a fault may fail this call: one on its own machine's mount since the turn began, less GRACE;
        for a lock another machine holds, one on any mount."""
        busy = "locked" in text or "busy" in text
        return any((f["on"] == m.name or busy) and f["kind"] in EIO_KINDS and (f["healed"] or time.time()) + GRACE >= began for f in self.faults)

    def outage(self, m, began, ended):
        self.faults.append({"kind": "gone", "on": m.name, "at": began, "healed": ended, "planned": False})

    def watch(self):
        """Reads every machine each 5 s: a daemon gone unasked, wrong bytes, an error no fault explains or a silence ends the run."""
        silent = {}
        while not self.over:
            for m in self.ms:
                held = [f for f in self.faults if f["on"] == m.name and (f["healed"] is None or f["healed"] > time.time() - HANG)]
                try:
                    r = m.ask("look", 30, offsets=m.offsets)
                except (Down, Failed) as e:
                    if isinstance(e, Failed):
                        self.fail(str(e))
                    if m.name not in silent and time.monotonic() - m.heard > 45:
                        silent[m.name] = {"kind": "gone", "on": m.name, "at": time.time() - 45, "healed": None, "planned": False}
                        self.faults.append(silent[m.name])
                        self.alarm(f"{m.name} says nothing: asleep, off or out of reach")
                    continue
                if f := silent.pop(m.name, None):
                    f["healed"] = time.time()
                    m.gone += f["healed"] - f["at"]
                    self.log(f"{m.name} is back after {f['healed'] - f['at']:.0f} s")
                for n, rc in r["procs"].items():
                    if rc is not None and not n.startswith("w-") and not self.down_ok(m, n):
                        self.fail(f"{m.name}: daemon {n} exited by itself with {rc}")
                    if rc is not None and n.startswith("w-") and self.phase == "running" and not self.stopping():
                        self.fail(f"{m.name}: the {n[2:]} load ended by itself with {rc}")
                for n, l in r["logs"].items():
                    m.offsets[n] = l["end"]
                    m.last[n[2:]] = round(l["age"])
                    for line in l["text"].splitlines():
                        self.line(m, n[2:], line)
                    if l["age"] > HANG and self.phase == "running" and not held and not any(f["healed"] is None for f in self.faults):
                        self.fail(f"{m.name}: the {n[2:]} load did nothing for {l['age']:.0f} s")
            self.state()
            time.sleep(5)

    def alarm(self, text):
        self.alarms.append(f"{time.strftime('%T')} {text}")
        self.log("\aALARM:", text)

    def line(self, m, load, line):
        if line.startswith("ok"):
            self.oks[f"{load} on {m.name}"] += 1
        elif line.startswith("BAD"):
            self.fail(f"{m.name}: {load}: {line[4:]}")
        elif line.startswith("SQLITE the writer"):
            self.alarm(f"{m.name}: {line}; the run goes on, and fails at its end")
            self.sqlite = self.sqlite or f"{m.name}: {line}: the ALARM and SQLITE lines above, and each machine's logs/sqlite-*"
            threading.Thread(target=self.guard, args=(self.sqlite_state, len(self.alarms)), daemon=True).start()
        elif line.startswith("SQLITE"):
            self.log(f"{m.name}: {line}")
        elif w := re.match(r"(\d{9,})\S* (.*)", line):
            if self.excused(m, int(w[1]), w[2]):
                self.expected[f"{load} on {m.name}"] += 1
                with open(f"{self.dir}/expected.log", "a") as f:
                    f.write(f"{m.name} {load} {line}\n")
            else:
                self.fail(f"{m.name}: {load}: {w[2][:400]}, with no fault on its machine")

    def sqlite_state(self, n):
        """Every mount's copy of the database and its journal, then what its integrity check says."""
        for step in (f"sh -c {shlex.quote(SQLITE_COPY)} sh mnt/w {n}", "python3 sqlite.py check mnt/w/db 2>&1 | tail -n 2"):
            for m in self.ms:
                if m.mount:
                    try:
                        self.log(f"SQLITE {m.name}:", m.sh(step, 300)["out"].strip()[-1500:])
                    except (Down, Failed) as e:
                        self.log(f"SQLITE {m.name}: {e!r}")

    def minutely(self):
        """The status each minute in the log, which outlives a job cut at its limit."""
        while not self.over:
            time.sleep(60)
            rc, text = self.status()
            self.log(f"status, exit {rc}:\n" + "\n".join("    " + x[:240] for x in text.splitlines()[:3 if rc == 0 else 14]))

    def down_ok(self, m, n):
        # An answer read as the daemon came back may still say it is down.
        return any(f["on"] == m.name and f["kind"] == f"kill-{n}" and (f["healed"] or time.time()) > time.time() - 10 for f in self.faults) or n in m.resting

    # The trouble.
    def plan(self):
        """The faults, drawn from the seed: every kind on every machine it fits before one comes twice."""
        rng, mounts = random.Random(self.a.seed), [m.name for m in self.ms if m.can_mount]
        every = [m.name for m in self.ms]
        fits = {"kill-storage": every, "kill-ctl": every, "kill-client": mounts, "cut": every, "pause": every,
                "slow-disk": [m.name for m in self.ms if m.has["priv"] == "root"]}
        kinds = self.a.faults.split(",") if self.a.faults else ["kill-storage"] if self.a.suite == "short" else list(fits)
        if bad := set(kinds) - set(fits):
            raise Failed(f"--faults knows {', '.join(fits)}, not {', '.join(bad)}")
        lasts = {"kill-storage": (5, 60), "kill-ctl": (5, 60), "kill-client": (0, 10), "cut": (15, 90), "pause": (15, 240), "slow-disk": (120, 300)}
        at, bag, plan, total = 0, [], [], self.a.minutes * 60
        gap = (lambda: total * 0.4) if self.a.suite == "short" and not self.a.faults else (lambda: rng.uniform(*self.a.every) * 60)
        while (at := at + gap()) < total * 0.9 or not plan:
            if not bag:
                bag = [(k, n) for k in kinds for n in fits[k]]
                rng.shuffle(bag)
            if not bag:
                break
            k, n = bag.pop()
            plan.append({"in": round(at), "kind": k, "on": n, "for": round(rng.uniform(*lasts[k]))})
            if self.a.suite == "short" and not self.a.faults:
                break
        if plan:
            plan[0]["in"] = min(plan[0]["in"], round(total * 0.4))
        return plan

    def trouble(self, plan):
        start = time.monotonic()
        for p in plan:
            self.sleep(start + p["in"] - time.monotonic())
            if self.phase != "running" or self.stopping() or self.problem:
                return
            m = next(m for m in self.ms if m.name == p["on"])
            f = {"kind": p["kind"], "on": m.name, "at": time.time(), "healed": None, "planned": True}
            self.log(f"fault: {p['kind']} on {m.name} for {p['for']} s")
            self.faults.append(f)
            try:
                self.one(m, p, f)
            except Down:
                f["healed"] = f["healed"] or time.time()
                self.log(f"{m.name} went out of reach in the middle of it")
                continue
            took = self.healthy(f"the cluster after {p['kind']} on {m.name}")
            f["healthy"] = round(took)
            self.log(f"healed; healthy after {took:.0f} s")

    def during(self, f):
        """The operator's views half a minute into a fault, when a call still waiting is past every failover."""
        self.sleep(30)
        if f["healed"]:
            return
        rc, text = self.status()
        for cmd in ("explain mount 1", "facts --diff"):
            for m in self.ms:
                if m.name != f["on"] and m.mount:
                    try:
                        text += f"\n==== {cmd}\n" + m.ask("sh", 45, script=f"rock-solid {cmd} -nodes {self.admins} -kubectl none", timeout=30)["out"]
                        break
                    except (Down, Failed):
                        continue
        if not f["healed"]:
            with open(f"{self.dir}/during-{self.faults.index(f):02}-{f['kind']}-{f['on']}.txt", "w") as o:
                o.write(text)

    def one(self, m, p, f):
        kind = p["kind"]
        threading.Thread(target=self.during, args=(f,), daemon=True).start()
        if kind.startswith("kill-"):
            n = kind[5:]
            adopted = "grep -c 'adopted at' logs/client.log"
            had = int(m.sh(adopted)["out"] or 0) if n == "client" else 0
            m.sure("signal", sig=signal.SIGKILL, names=[n])
            self.sleep(p["for"])
            m.sure("restart", name=n)
            if n == "client":
                self.wait_for(lambda: int(m.sh(adopted)["out"] or 0) > had, 120, f"adoption of {m.name}'s mount by the next daemon")
        elif kind == "cut":
            m.set_cut(True)
            self.sleep(p["for"])
            m.set_cut(False)
        elif kind == "pause":
            # What a sleep stops but for the kernel and its clocks: only a real one tests those.
            m.set_cut(True)
            m.sure("signal", sig=signal.SIGSTOP)
            self.sleep(p["for"])
            m.sure("signal", sig=signal.SIGCONT)
            m.set_cut(False)
        elif kind == "slow-disk":
            r = m.sure("slow", iops=60)
            if r["rc"]:
                f["kind"] = "none (slow-disk refused)"
                self.log(f"{m.name} cannot slow its disk: {r['out'].strip()[-200:]}")
            else:
                self.sleep(p["for"])
                m.sure("slow", iops=0)
        f["healed"] = time.time()

    # The end: stop the load, then every check.
    def finish(self):
        self.log("time is up: stopping the load")
        mounts = [m for m in self.ms if m.mount]
        for m in self.ms:
            m.sure("sh", script="touch stop")
        loads = {m.name: [n for n in m.offsets] for m in mounts}
        self.wait_for(lambda: all(r["procs"].get(n) is not None for m in mounts for r in [m.sure("look", offsets={})] for n in loads[m.name]), 600, "end of every load, so one hangs")
        for m in mounts:
            bad = {n: rc for n, rc in m.sure("look", offsets={})["procs"].items() if n.startswith("w-") and rc}
            if bad:
                raise Failed(f"{m.name}: loads ended with {bad}")
        time.sleep(6)  # the watch reads their last lines
        self.healthy("the cluster at the end")
        self.state("checking")
        self.collect()
        self.history()
        if not self.a.faults:  # diagnosis: the job has 60 minutes
            self.compare(mounts, "every machine up")
        if self.a.suite == "night" and self.a.faults:
            for m in mounts:
                self.push(m, f"{m.name}-w-sqlite.acked")
                x = m.sh(f"python3 sqlite.py check mnt/w/db {m.name}-w-sqlite.acked", 1200)
                self.log(f"SQLite from {m.name}:", x["out"].strip()[-1200:])
                if x["rc"]:
                    self.sqlite = self.sqlite or f"SQLite from {m.name}: {x['out'].strip()[-600:]}"
        if self.a.suite == "night" and not self.a.faults:
            for m in mounts:
                acks = [f"{x.name}-w-sqlite.acked" for x in mounts]
                for f in acks:
                    self.push(m, f)
                self.log(f"SQLite from {m.name}:", self.must(m, f"python3 sqlite.py check mnt/w/db {' '.join(acks)}", 1200).strip().splitlines()[-1])
        for k in range(5):  # diagnosis: quick restarts, each a chance to stop the PGs
            for gone in self.ms:
                gone.resting = ("storage",)
                gone.sure("stop", 60, names=["storage"])
                time.sleep(40)
                gone.sure("restart", name="storage")
                time.sleep(2)
                gone.resting = ()
                took = self.healthy(f"diagnosis: round {k}, the cluster after {gone.name}'s storage node came back")
                self.log(f"round {k}: healthy {took:.0f} s after {gone.name}'s storage node came back")
                if took > 60:
                    raise Failed(f"diagnosis: round {k}, healthy only {took:.0f} s after {gone.name}'s storage node came back")
        # Each node's copy away in turn: what is read then has only the other two.
        for gone in self.ms:
            self.log(f"reading everything with {gone.name}'s storage node stopped")
            gone.resting = ("storage",)
            gone.sure("stop", 60, names=["storage"])
            self.compare(mounts, f"{gone.name}'s storage node stopped")
            gone.sure("restart", name="storage")
            time.sleep(2)
            gone.resting = ()
            took = self.healthy(f"the cluster after {gone.name}'s storage node came back")
            self.log(f"healthy {took:.0f} s after {gone.name}'s storage node came back")
            if took > 60:
                raise Failed(f"diagnosis: healthy only {took:.0f} s after {gone.name}'s storage node came back")
        for cmd in ("audit", "facts --diff"):
            r = self.ms[0].sh(f"rock-solid {cmd} -nodes {self.admins} -kubectl none", 120)
            with open(f"{self.dir}/{cmd.split()[0]}.txt", "w") as f:
                f.write(r["out"])
            if r["rc"]:
                raise Failed(f"rock-solid {cmd} exits {r['rc']}: {cmd.split()[0]}.txt")
        for m in self.ms:
            m.resting = ("storage", "client", "ctl", "holder")
            self.must(m, "umount mnt 2>/dev/null || umount -l mnt" if m.mount else "true")
        for m in self.ms:
            m.sure("stop", 90, names=["client", "holder", "storage", "ctl"])
            r = m.sh("rock-solid inspect disk > inspect.json 2>logs/inspect.err || { tail -3 logs/inspect.err; false; }", 600)
            if r["rc"]:
                raise Failed(f"{m.name}: rock-solid inspect cannot read its disk: {r['out'].strip()}")

    def compare(self, mounts, how):
        """One digest of the volume from every mount, and each acknowledged small file, read past the kernels' caches."""
        got = {}
        for m in mounts:
            r = self.must(m, f"python3 home-cluster.py tree {m.dir}/mnt/w", 1800)
            got[m.name] = r.split()
            if self.a.suite == "night":
                for x in mounts:
                    self.push(m, f"{x.name}-w-small.acked")
                r = m.sh(f"python3 home-cluster.py verify {m.dir}/mnt/w " + " ".join(f"{x.name}-w-small.acked" for x in mounts), 1800)
                if r["rc"]:
                    raise Failed(f"{m.name}, {how}: {r['out'].strip()[-600:]}")
        if len({g[0] for g in got.values()}) != 1:
            for m in mounts:
                m.sh(f"cd mnt/w && find . -type f -print0 | sort -z | xargs -0r sha256sum >{m.dir}/logs/tree.txt", 1800)
            raise Failed(f"{how}, the mounts read different trees: {got}; each machine's logs/tree.txt lists them")
        self.log(f"{how}: the {len(got)} mounts read the same {next(iter(got.values()))[1]} files")

    def push(self, m, name):
        """A file of the run's folder onto a machine, once."""
        if name not in m.pushed:
            m.pushed.add(name)
            r = m.shell(f"cat >{shlex.quote(m.dir)}/{name}", 300, open(f"{self.dir}/{name}", "rb").read())
            if r.returncode:
                raise Failed(f"{m.name}: {r.stderr.decode()}")

    def collect(self):
        for m in self.ms:
            for f in ("w-hist.hist", "w-small.acked", "w-sqlite.acked"):
                r = m.shell(f"cat {shlex.quote(m.dir)}/{f} 2>/dev/null", 900)
                if r.returncode == 0:
                    with open(f"{self.dir}/{m.name}-{f}", "wb") as o:
                        o.write(r.stdout)

    def history(self):
        hosts = [f"{m.name}={self.dir}/{m.name}-w-hist.hist,{self.dir}/{m.name}.clock" for m in self.ms if os.path.exists(f"{self.dir}/{m.name}-w-hist.hist")]
        if not hosts:
            return
        r = out(f"{self.dir}/filehist", "check", "-json", *hosts, timeout=1800)
        if r.returncode not in (0, 1):
            raise Failed(f"the history cannot be checked: {r.stderr.strip()}")
        self.hist = json.loads(r.stdout)
        with open(f"{self.dir}/history.json", "w") as f:
            f.write(r.stdout)
        if self.hist["break"]:
            raise Failed("the history breaks close-to-open: " + self.hist["break"])

    def evidence(self):
        """What explains a failure: the operator's views and a support bundle, then every log."""
        if self.problem:
            for name, cmd in (("status.txt", "status"), ("status.json", "status -o json"), ("facts-diff.txt", "facts --diff"), ("audit.txt", "audit"),
                              ("bundle.txt", "support-bundle -no-redact -since 2h -o logs/bundle.tar.gz")):
                for m in self.ms:
                    try:
                        r = m.ask("sh", 200, script=f"rock-solid {cmd} -nodes {self.admins} -kubectl none", timeout=180)
                    except (Down, Failed, AttributeError):
                        continue
                    with open(f"{self.dir}/{name}", "w") as f:
                        f.write(r["out"])
                    break
            for m in self.ms:
                try:
                    m.ask("signal", 30, sig=signal.SIGQUIT, names=["ctl", "storage", "client"])  # each prints its goroutines as it ends
                except (Down, Failed):
                    pass
            time.sleep(3)
        for m in self.ms:
            try:
                r = m.shell(f"cd {shlex.quote(m.dir)} && tar -cz --ignore-failed-read logs $(ls inspect.json w-* 2>/dev/null)", 900)
                os.makedirs(f"{self.dir}/{m.name}", exist_ok=True)
                subprocess.run(["tar", "-xz", "-C", f"{self.dir}/{m.name}"], input=r.stdout, check=False, stderr=subprocess.DEVNULL)
            except (subprocess.TimeoutExpired, OSError) as e:
                self.log(f"{m.name}: its logs were not fetched: {e}")

    def print_logs(self):
        """Every daemon's log, recorder and support bundle, packed into the output: a hosted runner's disk goes away with it.
        Only for nodes of one machine, as that output is public."""
        keep = [f for f in sorted(os.listdir(self.dir)) if f.endswith((".txt", ".json", ".log"))] + [f"{m.name}/logs" for m in self.ms if os.path.isdir(f"{self.dir}/{m.name}/logs")]
        keep += ["views"] if os.path.isdir(f"{self.dir}/views") else []
        sudo = ["sudo", "-n"] if out("sudo", "-n", "true").returncode == 0 else []  # the daemons' recorders are root's
        newer = time.strftime("%F %T", time.localtime(time.time() - 1500))
        for less in ([], ["--exclude=bundle.tar.gz"], ["--exclude=bundle.tar.gz", "--exclude=rec-client", f"--newer-mtime={newer}"], ["--exclude=bundle.tar.gz", "--exclude=rec-*"]):
            packed = subprocess.run([*sudo, "tar", "-cJ", *less, "-C", self.dir, *keep], stdout=subprocess.PIPE, check=False).stdout
            if len(packed) <= 30 << 20:
                break
        if len(packed) > 30 << 20:
            self.log(f"the logs are {len(packed) >> 20} MiB packed, too long to print")
            return
        text = base64.b64encode(packed).decode()
        print(f"==== logs, {len(packed) >> 10} KiB; unpack: sed -n '/^==== logs,/,/^==== logs end/p' OUTPUT | grep -v '^====' | base64 -d | tar -xJ")
        print("\n".join(text[i:i + 4000] for i in range(0, len(text), 4000)))
        print("==== logs end", flush=True)

    def down(self, wipe):
        left = []
        for m in self.ms:
            m.set_cut(False)
            try:
                m.ask("quit", 60, wipe=wipe)
            except (Down, Failed):
                left.append(m)
        self.over = True
        time.sleep(1.5)
        for m in self.ms:
            if m.tunnel and m.tunnel.poll() is None:
                m.tunnel.kill()
            if m.link and m.link.poll() is None:
                m.link.kill()
            if wipe and m not in left:
                m.shell(f"rmdir {shlex.quote(m.dir)}")
        if self.ms[0].local:
            for n in [*(m.i for m in self.ms), "hub"]:
                out("sudo", "-n", "ip", "netns", "del", f"{self.ns}-{n}")
        for k in self.kids:
            k.terminate()
        for m in left:
            self.log(f"{m.name} did not answer the end: `scripts/home-cluster.sh down` once it is back")

    def verdict(self):
        gone = {m.name: m.gone for m in self.ms if m.gone > 600}
        idle = [k for m in self.ms if m.mount for k in (f"{n[2:]} on {m.name}" for n in m.offsets) if not self.oks[k] and not k.startswith(("hist", "sqlite"))]
        h = getattr(self, "hist", None)
        acked = lambda m: f"{self.dir}/{m.name}-w-sqlite.acked"
        idle += [f"sqlite on {m.name}" for m in self.ms if h and "w-sqlite" in m.offsets and not (os.path.exists(acked(m)) and os.path.getsize(acked(m)))]
        idle += [f"hist on {n}" for n, c in (h or {}).get("per_host", {}).items() if c < 100]
        if self.problem:
            word = "FAILED"
        elif gone or idle or (h is None and self.a.suite != "up"):
            word = "INCOMPLETE, no pass"
        else:
            word = "PASSED"
        lines = [f"==== home-cluster {self.a.suite}: {word}; {(time.time() - self.began) / 60:.0f} min on {', '.join(m.name for m in self.ms)}, seed {self.a.seed}"]
        lines += [f"  why: {self.problem}"] if self.problem else []
        for f in ("status-unhealthy.txt", "status.txt"):  # the logs may be on a machine that goes away
            if self.problem and os.path.exists(f"{self.dir}/{f}"):
                lines += [f"  {f}:"] + ["    " + l[:300] for l in open(f"{self.dir}/{f}").read().splitlines()[:260]]
        lines += [f"  {n} was gone {s / 60:.0f} min" for n, s in gone.items()] + [f"  no round of {k}" for k in idle]
        bare = [m.name for m in self.ms if not m.mount]
        lines.append(f"  mounts: {', '.join(m.name for m in self.ms if m.mount) or 'none'}" + (f"; NONE ON {', '.join(bare)}" if bare else ""))
        lines += [f"  NO GO BUILD ON {', '.join(self.unbuilt)}: the git load only cloned there"] if self.unbuilt else []
        done = [f for f in self.faults if f["planned"]]
        lines.append(f"  faults: {len(done)}" + (" (" + ", ".join(f"{k} {n}" for k, n in collections.Counter(f["kind"] for f in done).items()) + ")" if done else "")
                     + f"; slowest back to healthy: {max([f.get('healthy', 0) for f in done], default=0)} s; unplanned outages: {len(self.faults) - len(done)}")
        lines.append("  rounds: " + (", ".join(f"{k} {n}" for k, n in sorted(self.oks.items())) or "none counted") + f"; calls a fault failed, as it may: {sum(self.expected.values())}")
        if h:
            lines.append(f"  history: {h['ops']} operations, {h['reads']} reads ({h['cross_reads']} of another machine's bytes), {h['closes']} closes, {h['unended']} never ended, "
                         f"clocks known to {h['widened_ms']:.1f} ms: " + ("BROKEN" if h["break"] else "close-to-open holds"))
            for s in h["stalls"][:3]:
                during = next((f"{f['kind']} on {f['on']}" for f in reversed(self.faults) if f["at"] - 5 <= s["at"] + s["seconds"] and s["at"] <= (f["healed"] or time.time()) + GRACE), "no fault")
                lines.append(f"  stall: {s['seconds']:.1f} s, a {s['op']} on {s['host']} at {time.strftime('%T', time.localtime(s['at']))}, during {during}")
        lines += [f"  alarm: {x}" for x in self.alarms[-5:]]
        lines.append(f"  logs: {self.dir}")
        with open(f"{self.dir}/verdict.txt", "w") as f:
            f.write("\n".join(lines) + "\n")
        print("\n".join(lines), flush=True)
        return {"P": 0, "F": 1, "I": 3}[word[0]]

    def go(self):
        placed = False
        try:
            if not self.check():
                raise Failed("a machine cannot take part, see above")
            plan = [] if self.a.suite == "up" else self.plan()
            with open(f"{self.dir}/plan.json", "w") as f:
                json.dump(plan, f, indent=1)
            placed = True
            self.up()
            threading.Thread(target=self.guard, args=(self.watch,), daemon=True).start()
            threading.Thread(target=self.guard, args=(self.minutely,), daemon=True).start()
            if self.a.suite == "up":
                self.state("up")
                self.log("up until `scripts/home-cluster.sh down`")
                while not self.stopping() and not self.problem:
                    time.sleep(2)
            else:
                for p in plan:
                    self.log(f"planned: at {p['in'] // 60}:{p['in'] % 60:02} {p['kind']} on {p['on']} for {p['for']} s")
                self.loads()
                self.ends = time.time() + self.a.minutes * 60
                self.state("running")
                self.log(f"the load runs until {time.strftime('%F %T', time.localtime(self.ends))}")
                threading.Thread(target=self.guard, args=(self.trouble, plan), daemon=True).start()
                self.sleep(self.a.minutes * 60)
                self.phase = "stopping the load"  # no further fault begins
                self.wait_for(lambda: self.problem or not any(f["healed"] is None and f["planned"] for f in self.faults), 900, "heal of the last fault")
                if not self.problem:
                    os.path.exists(f"{self.dir}/stop") and os.unlink(f"{self.dir}/stop")  # stopped early, a run is still checked
                    self.finish()
        except (Failed, Down, subprocess.SubprocessError, OSError) as e:
            self.fail(f"{e}" if isinstance(e, Failed) else repr(e))
        except KeyboardInterrupt:
            self.fail("interrupted")
        if self.sqlite:
            self.fail(self.sqlite)
        signal.signal(signal.SIGINT, signal.SIG_IGN)
        if placed:
            self.state("collecting the logs")
            self.evidence()
            # A failed run's disks stay for `rock-solid inspect`, until down.
            keep = bool(self.problem) and not self.a.wipe
            self.down(not keep)
            if keep:
                self.log("the machines keep their folders, disks included; `scripts/home-cluster.sh down` removes them")
        rc = self.verdict()
        if self.problem and self.ms[0].local and os.environ.get("GITHUB_ACTIONS"):
            self.print_logs()
        self.state("over: " + ("failed" if rc == 1 else "incomplete" if rc else "passed"))
        return rc

    def guard(self, f, *args):
        try:
            f(*args)
        except Exception as e:  # noqa: BLE001 - a thread that dies quietly would leave the run unwatched
            self.fail(f"{e}" if isinstance(e, Failed) else f"{f.__name__}: {e!r}")


def run_state(d):
    """A run's state with whether its controller lives; None for a folder without one."""
    try:
        s = json.load(open(f"{d}/state.json"))
    except (OSError, ValueError):
        return None
    s["alive"] = "home-cluster" in out("ps", "-p", str(s["pid"]), "-o", "command=").stdout
    return s


def newest():
    runs = sorted(d for d in os.listdir(BASE) if d.startswith("run.") and run_state(f"{BASE}/{d}")) if os.path.isdir(BASE) else []
    if not runs:
        sys.exit("home-cluster: no run here")
    return f"{BASE}/{runs[-1]}", run_state(f"{BASE}/{runs[-1]}")


def status():
    d, s = newest()
    print(f"{s['suite']} on {s['hosts']}: {s['phase']}, {(time.time() - s['began']) / 60:.0f} min in" + (f", load ends {time.strftime('%T', time.localtime(s['ends']))}" if s["ends"] else ""))
    if not s["alive"] and not s["phase"].startswith("over"):
        print(f"ALARM: the controller stopped {(time.time() - s['at']) / 60:.0f} min ago without a verdict: that is no pass. `home-cluster.sh down` cleans up.")
    for n, m in s["machines"].items():
        print(f"  {n}: last heard {m['silent']} s before {time.strftime('%T', time.localtime(s['at']))}; " + (", ".join(f"{w} {a} s ago" for w, a in m["work"].items()) or "no load"))
    print(f"  faults so far: {len(s['faults'])}" + "".join(f"\n  ALARM {a}" for a in s["alarms"]))
    for f in ("status-last.txt", "verdict.txt"):
        if os.path.exists(f"{d}/{f}"):
            print(open(f"{d}/{f}").read().rstrip())
    return 0


def down():
    """Ends the newest run through its controller, then removes what any run left on its machines."""
    d, s = newest()
    if s["alive"] and not s["phase"].startswith("over"):
        open(f"{d}/stop", "w").close()
        print("asked the running controller to stop, check and clean up; waiting for it")
        while newest()[1]["alive"] and not newest()[1]["phase"].startswith("over"):
            time.sleep(3)
    rc = 0
    for i, n in enumerate(s["hosts"].split()):
        r = type("R", (), {"dir": d})()
        m = Machine(i + 1, n, r)
        folder = m.dir if m.local else f"$HOME/{FOLDER}"
        # The scope's processes are the folder's agent and its children: the unit's name says which run.
        script = f'''d={folder}; [ -e "$d" ] || {{ echo "nothing left"; exit 0; }}
s=; [ "$(stat -c %u "$d"/agent.sock 2>/dev/null || stat -c %u "$d"/disk 2>/dev/null || id -u)" = "$(id -u)" ] || s="sudo -n"
u=$(sed -n 's/.*"unit": "\\([^"]*\\)".*/\\1/p' "$d/agent.json" 2>/dev/null)
[ -z "$u" ] || $s systemctl stop "$u" 2>/dev/null || systemctl --user stop "$u" 2>/dev/null
$s rm -rf "$d" && echo "removed $d"'''
        try:
            r = m.shell(script, 120)
            said = (r.stdout + r.stderr).decode(errors="replace").strip()
        except subprocess.TimeoutExpired:
            said, r = "no answer", None
        rc = rc or (r is None or r.returncode != 0)
        print(f"{m.name}: {said}")
        if m.local:
            out("sudo", "-n", "ip", "netns", "del", f"{s['ns']}-{m.i}")
    if s["hosts"].startswith("local"):
        out("sudo", "-n", "ip", "netns", "del", f"{s['ns']}-hub")
    return int(rc)


def main():
    if len(sys.argv) > 2 and sys.argv[1] in ("agent", "link", "work", "tree", "verify", "trybuild"):
        what, rest = sys.argv[1], sys.argv[2:]
        if what == "agent":
            os.umask(0o022)
            conf = json.load(open(rest[0]))
            os.chdir(conf["dir"])
            return Agent(conf).serve()
        if what == "tree":
            return print(*tree(rest[0], True))
        return {"link": link, "verify": verify, "trybuild": trybuild, "work": lambda n, *a: globals()[f"work_{n}"](*a)}[what](*rest)
    p = argparse.ArgumentParser(prog="scripts/home-cluster.sh")
    p.add_argument("command", choices=["check", "up", "run", "status", "down"])
    p.add_argument("suite", nargs="?", choices=["short", "night"], default="short")
    p.add_argument("--hosts", default=os.environ.get("RS_HOME_HOSTS", "rs-ci lap lap2"))
    p.add_argument("--minutes", type=float)
    p.add_argument("--seed", type=int, default=int(time.time()))
    p.add_argument("--faults", default="")
    p.add_argument("--every", type=lambda s: tuple(map(float, s.split("-"))), default=(10, 20))
    p.add_argument("--cpu", type=float)
    p.add_argument("--mem", type=float)
    p.add_argument("--disk-gb", type=int)
    p.add_argument("--spare-gb", type=int, default=12)
    p.add_argument("--wipe", action="store_true")
    a = p.parse_args()
    if a.command in ("status", "down"):
        return {"status": status, "down": down}[a.command]()
    local = a.hosts.startswith("local")
    a.minutes = a.minutes or {"short": 30, "night": 480}[a.suite]
    a.cpu, a.mem = a.cpu or (1 if local else 2), a.mem or (2 if local else 3)
    a.disk_gb = a.disk_gb or (4 if a.suite == "short" else 12)
    if a.command == "up":
        a.suite = "up"
        a.minutes = 60 * 24
    os.makedirs(BASE, exist_ok=True)
    try:
        if a.command != "check" and any(s["alive"] and not s["phase"].startswith("over") for d in os.listdir(BASE) if (s := run_state(f"{BASE}/{d}"))):
            raise Failed("a run is under way: scripts/home-cluster.sh status")
        r = Run(a)
        if a.command == "check":
            ok = r.check()
            shutil.rmtree(r.dir)
            return 0 if ok else 1
        r.state()
        signal.signal(signal.SIGTERM, lambda *_: signal.raise_signal(signal.SIGINT))
        return r.go()
    except Failed as e:
        print("home-cluster:", e, file=sys.stderr)
        return 2


if __name__ == "__main__":
    sys.exit(main())
