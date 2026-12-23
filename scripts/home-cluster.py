#!/usr/bin/env python3
"""The program behind scripts/home-cluster.sh, whose head comment says how to use it.

The controller runs where the script is started. On each machine it starts this same file as an
agent, inside a capped systemd scope and a mount namespace of its own: the agent starts the daemons
and the workloads and answers the controller over a Unix socket, reached through ssh, so it lives on
when the link drops. The machines' daemons reach each other over ssh tunnels through the controller,
or, all on this machine, over a bridge between network namespaces.
"""
import argparse, base64, collections, concurrent.futures, fcntl, hashlib, json, os, random, re, runpy, shlex, shutil, signal, subprocess, sys, threading, time

HERE = os.path.dirname(os.path.abspath(__file__))
AGENT = "home-cluster-agent.py"
FOLDER = "rs-home-cluster"  # on every machine, under the home directory: all a run leaves there
BASE = os.environ.get("RS_HOME_BASE") or os.path.expanduser("~/.cache/rock-solid/home-cluster")
HEAL, FLAP, HANG, GRACE = 300, 600, 300, 60  # seconds: to be healthy again; more while damped; a workload silent; errors after a heal
SILENT, AWAY = 45, 600  # seconds without a word: a machine is taken as asleep; it is no longer waited for, once the load has ended
REST, ROOM = {"short": 1800, "night": 7200}, 3600  # seconds: what a run takes beside its load; its wait for the machines' ledgers without --by
LAST = 600  # seconds before its latest end at which a run leaves its checks, to fetch the logs and clean up
DEAD_MAN = int(os.environ.get("RS_HOME_DEAD_MAN") or 1800)  # an agent that heard no controller this long stops everything
FLOOR, WINDOWS = 5, 15  # GB that stay free on a machine's disk and on Windows' under WSL, or everything stops
FEW = 100  # operations, or reads held to another machine's close, below which a machine's history says nothing
# Past a machine's base: the voter, the storage node's own loop and its disk's, one port on, and the admin ports.
PORTS = VOTER, NODE, _, VOTER_ADMIN, NODE_ADMIN, CLIENT_ADMIN = 0, 10, 11, 50, 51, 52
PAGE = "docs/design/testing-home-cluster.md"
PRINTED = 30 << 20  # the most bytes of packed logs a hosted run prints
USER_TIMEOUT = 10  # after which the daemons' TCP gives up on a peer that answers nothing (internal/driver/tcp)
EIO_KINDS = ("kill-client", "cut", "pause", "gone")  # faults that may fail calls on their own machine's mount
# What a tool says of wrong bytes, which nothing excuses, and of a call that failed, which a fault may.
WRONG = runpy.run_path(f"{HERE}/{AGENT}")["WRONG"]
CALL = re.compile(r"input/output error|i/o error|unable to open database|transport endpoint|stale file handle|no such device|connection (abort|reset|refused|timed)|"
                  r"software caused|temporarily unavailable|\bbusy\b|\blocked\b|bus error|signal 7\b|exits -7\b", re.I)


class Down(Exception):
    """The machine's agent did not answer."""


class Unseen(Exception):
    """Something the verdict needs was not seen: no failure, and no pass."""


class Failed(Exception):
    pass


def out(*cmd, timeout=60, **kw):
    return subprocess.run(cmd, stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=timeout, text=True, **kw)


def say(text):
    try:
        print(text, flush=True)
    except OSError:  # the terminal is closed: the run's folder has it too
        pass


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
            self.dir, self.addr, self.reach = f"{run.dir}/{self.name}.node", f"10.77.1.{i}", "local"
        else:
            self.reach = dev(f"dev_machine {name} reach")
            host = dev(f"dev_host {name}")
            if not host or self.reach == "self":
                raise Failed(f"{name} is no machine of scripts/dev/machines with an address in dev-hosts")
            self.dir = f"$HOME/{FOLDER}"
            # Lima's config shares one connection: a cut must stop only the tunnel, so nothing shares here.
            self.ssh = [*dev(f"dev_ssh_to {name}").split(), "-o", "ControlMaster=no", "-o", "ControlPath=none", "-o", "BatchMode=yes",
                        "-o", "ConnectTimeout=10", "-o", "ServerAliveInterval=5", "-o", "ServerAliveCountMax=6", host]
            self.addr = "127.0.0.1"
        # A laptop is somebody's: nothing runs as root there, whatever its sudo allows.
        self.ours = self.reach in ("local", "vm")
        self.sudo = "s=; ! sudo -n true 2>/dev/null || s='sudo -n'\n" if self.ours else "s=\n"
        self.base = 21000 + 100 * i
        self.waits, self.n, self.io, self.link = {}, 0, threading.Lock(), None
        self.heard, self.dead, self.gone = None, False, 0.0  # when it last said a word, whether its agent is no more, the seconds it was away
        self.tunnel, self.cut, self.broken = None, False, False
        self.placed, self.mount, self.offsets, self.resting, self.pushed = False, False, {}, (), set()
        self.last = {}

    def port(self, k):
        return f"{self.addr}:{self.base + k}"

    def shell(self, script, timeout=60, stdin=None, stdout=subprocess.PIPE):
        # A session of its own, here and below, so a terminal's Ctrl-C ends the controller and not its links.
        cmd = ["bash", "-c", script] if self.local else [*self.ssh, script]
        return subprocess.run(cmd, stdout=stdout, stderr=subprocess.PIPE, timeout=timeout, start_new_session=True,
                              **({"input": stdin} if stdin is not None else {"stdin": subprocess.DEVNULL}))

    def text(self, script, timeout=60):
        r = self.shell(script, timeout)
        if r.returncode:
            raise Failed(f"{self.name}: {(r.stderr or r.stdout).decode(errors='replace').strip()[-400:]}")
        return r.stdout.decode().strip()

    def fetch(self, script, path, seconds=900):
        """What script prints there, into a file here, which appears only when it is whole; else why not."""
        try:
            with open(f"{path}.part", "wb") as f:
                r = self.shell(script, seconds, stdout=f)
        except subprocess.TimeoutExpired:
            return f"no end after {seconds} s"
        if r.returncode:
            return f"exit {r.returncode}: {r.stderr.decode(errors='replace').strip()[-300:]}"
        os.replace(f"{path}.part", path)
        return ""

    def save_logs(self):
        """Its logs into the run's folder; why not, when some are missing."""
        # As root where the agent is: the daemons' recorders are root's. A log that grows meanwhile is tar's exit 1.
        dest = f"{self.run.dir}/{self.name}"
        why = self.fetch(f"""{self.sudo}cd "{self.dir}" || exit 9
            $s tar -cz agent.json logs $(ls -d inspect.json w-* fsxlog 2>/dev/null); r=$?; [ $r = 1 ] || exit $r""", f"{dest}.tgz")
        if why:
            return why
        try:
            os.makedirs(dest, exist_ok=True)
            r = out("tar", "-xzf", f"{dest}.tgz", "-C", dest, timeout=600)
            os.unlink(f"{dest}.tgz")
            return r.stderr.strip()[-300:] if r.returncode else ""
        except (OSError, subprocess.SubprocessError) as e:
            return repr(e)

    def clean(self, wipe):
        """Ends what the run named by the folder still has there, a start still waiting for room too, each known by the
        unit's name in its command line; then removes the folder, if wipe. What it did, and whether all of it."""
        script = f"""d="{self.dir}"; [ -e "$d" ] || {{ echo "nothing left"; exit 0; }}
{self.sudo}u=$(sed -n 's/.*"unit": "\\([^"]*\\)[.]scope".*/\\1/p' "$d/agent.json" 2>/dev/null)
ours() {{ pgrep -f -- "--unit=[r]${{u#r}}( |$)"; }}
if [ -n "$u" ]; then
	p=$(ours) && $s kill $p 2>/dev/null
	$s systemctl stop "$u.scope" 2>/dev/null || systemctl --user stop "$u.scope" 2>/dev/null
	for i in 1 2 3 4 5 6 7 8 9 10; do ours >/dev/null || break; sleep 1; done
	if ours || systemctl is-active -q "$u.scope" 2>/dev/null || systemctl --user is-active -q "$u.scope" 2>/dev/null; then echo "$u does not end, $d stays"; exit 1; fi
fi
{'$s rm -rf "$d" && echo "removed $d"' if wipe else 'echo "stopped; $d stays"'}"""
        try:
            r = self.shell(script, 150)
        except subprocess.TimeoutExpired:
            return "no answer", False
        if wipe and r.returncode == 0:
            open(f"{self.run.dir}/clean-{self.name}", "w").close()  # so `down` asks it no more
        return (r.stdout + r.stderr).decode(errors="replace").strip(), r.returncode == 0

    # The link: requests by id over one ssh, its reader a thread that connects again until the run ends.
    def connect(self):
        self.heard = time.monotonic()
        self.run.thread(self.reader)

    def silence(self):
        return time.monotonic() - self.heard if self.heard else 0

    def asleep(self):
        return self.dead or self.silence() > SILENT

    def reader(self):
        cmd = f"python3 {shlex.quote(self.dir)}/{AGENT} link {shlex.quote(self.dir)}/agent.sock"
        while not self.run.over:
            with open(f"{self.run.dir}/link-{self.name}.log", "ab") as log:
                self.link = subprocess.Popen(["bash", "-c", cmd] if self.local else [*self.ssh, cmd], stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=log, bufsize=0, start_new_session=True)
            for line in self.link.stdout:
                at = time.clock_gettime_ns(time.CLOCK_MONOTONIC_RAW)
                try:
                    r = json.loads(line)
                except ValueError:
                    break  # the link was cut inside an answer
                if "dead" in r:
                    self.dead = r["dead"]
                    break
                self.heard = time.monotonic()
                w = self.waits.pop(r["id"], None)
                if w:
                    w[1] = {**r, "at": at}
                    w[0].set()
            self.link.kill()
            self.link.wait()
            for k in list(self.waits):
                w = self.waits.pop(k, None)
                if w:
                    w[0].set()
            if self.dead:
                return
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
        """ask, again until the machine answers or is given up: for requests that do no harm twice."""
        end = time.monotonic() + wait + AWAY
        while True:
            try:
                return self.ask(do, wait, **args)
            except Down:
                self.run.heed(self.name)
                if not self.run.sleeper() and time.monotonic() > end:
                    raise Failed(f"{self.name} answers, but not to: {do} {args.get('script', '')[:80]}") from None
                time.sleep(2)

    def sh(self, script, timeout=60):
        while True:
            r = self.sure("sh", timeout + 15, script=script, timeout=timeout)
            if r["rc"] != 124 or not self.run.sleeper():  # what hung while a machine was asleep may have hung for its copies
                return r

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
        # A dropped connection's sshd may hold the ports until its TCP gives up: it is ended first, if the process of the number it left
        # is still the one that started then, in this boot.
        who = "who() { echo \"$1 $(cat /proc/sys/kernel/random/boot_id) $(sed 's/.*) //' /proc/$1/stat | cut -d' ' -f20)\"; }"
        clear = f"{who}; read -r p rest 2>/dev/null <{d}/tunnel.pid || exit 0; [ ! -r /proc/$p/stat ] || [ \"$(who $p)\" != \"$p $rest\" ] || kill $p"
        cmd = f"{who}; who $PPID >{d}/tunnel.pid; echo up; exec cat"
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
                self.tunnel = subprocess.Popen([self.ssh[0], "-o", "ExitOnForwardFailure=yes", "-o", "ServerAliveInterval=2", "-o", f"ServerAliveCountMax={USER_TIMEOUT // 2}", *fwd, *self.ssh[1:], cmd], stdin=subprocess.PIPE, stdout=log, stderr=log, start_new_session=True)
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
r=no; [ "$(id -u)" != 0 ] && ! sudo -n true 2>/dev/null || r=yes; echo "root $r"
unshare -Urm true 2>/dev/null && echo "userns yes" || echo "userns no"
echo "linger $(loginctl show-user "$(id -un)" -p Linger --value 2>/dev/null || echo no)"
[ -w /dev/fuse ] && echo "fuse yes" || echo "fuse no"
echo "uring $(cat /proc/sys/kernel/io_uring_disabled 2>/dev/null || echo 9)"
free() { [ -d "$1" ] && df -Pk "$1" | awk 'NR == 2 { print int($4 / 1048576) }' || echo -; }
echo "free $(free "$HOME")"; echo "windows $(free /mnt/c)"; echo "up $(cut -d. -f1 /proc/uptime)"
on=; low=; for p in ${RS_HOME_POWER:-/sys/class/power_supply}/*; do
	t=$(cat "$p/type" 2>/dev/null)
	[ "$t" = Battery ] || [ "$(cat "$p/online" 2>/dev/null)" != 1 ] || on=1
	[ "$t:$(cat "$p/status" 2>/dev/null)" != Battery:Discharging ] || [ "$(cat "$p/scope" 2>/dev/null)" = Device ] || low=1
done; [ -n "$low" ] && [ -z "$on" ] && echo "power battery" || echo "power mains"
echo "avail $(awk '/^MemAvailable/ { print int($2 / 1024) }' /proc/meminfo)"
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
        self.a, self.over, self.judged, self.faults, self.problem, self.missed, self.unbuilt, self.admins = a, False, False, [], None, [], [], ""
        self.phase, self.began, self.alarms, self.expected, self.oks = "starting", time.time(), [], collections.Counter(), collections.Counter()
        self.lock, self.ends, self.hist, self.planned, self.unrun, self.twice = threading.Lock(), None, None, [], {}, collections.Counter()
        self.dir = f"{BASE}/run.{time.strftime('%Y%m%d-%H%M%S')}"
        os.makedirs(self.dir)
        self.held = open(f"{self.dir}/lock", "w")  # for as long as this controller lives: run_state
        fcntl.flock(self.held, fcntl.LOCK_EX)
        self.ns = "rs-hc" + hashlib.sha256(self.dir.encode()).hexdigest()[:6]
        self.ms, self.kids = [], []
        self.ms = [Machine(i + 1, n, self) for i, n in enumerate(a.hosts.split())]
        names = [m.name for m in self.ms]
        if len(names) < 3 or len(set(names)) != len(names) or len({m.local for m in self.ms}) != 1 or len(names) > 7:
            raise Failed("--hosts takes three to seven different machines, or local as often")

    def log(self, *words):
        line = f"{time.strftime('%F %T')} {' '.join(map(str, words))}"
        say(line)
        with open(f"{self.dir}/run.log", "a") as f:
            f.write(line + "\n")

    def state(self, phase=None):
        self.phase = phase or self.phase
        s = {"pid": os.getpid(), "placed": [m.name for m in self.ms if m.placed], "phase": self.phase, "began": self.began, "at": time.time(), "suite": self.a.suite, "hosts": self.a.hosts, "ns": self.ns,
             "ends": self.ends, "faults": self.faults, "alarms": self.alarms, "ok": self.oks, "expected": self.expected,
             "machines": {m.name: {"silent": round(m.silence()), "mount": m.mount, "work": m.last} for m in self.ms}}
        with open(f"{self.dir}/state.tmp", "w") as f:
            json.dump(s, f, indent=1)
        os.replace(f"{self.dir}/state.tmp", f"{self.dir}/state.json")

    def stopping(self):
        return self.over or os.path.exists(f"{self.dir}/stop")

    def heed(self, what):
        """Ends a wait once the run is over, and on a request to stop before the load began; later that ends only the load."""
        if self.over:
            raise Down(what)
        if self.stopping() and not self.ends:
            raise Failed(f"stopped while waiting for {what}")

    def sleep(self, seconds):
        """Ends early with the phase it began in, on a failure and on a request to stop."""
        end, phase = time.monotonic() + seconds, self.phase
        while time.monotonic() < end and self.phase == phase and not self.stopping() and not self.problem and not any(m.dead for m in self.ms):
            time.sleep(min(1, max(0, end - time.monotonic())))

    def thread(self, f, *args):
        """f in a thread of its own; one that died quietly would leave the run unwatched."""
        def guard():
            try:
                f(*args)
            except Unseen as e:
                self.miss(str(e))
            except Exception as e:  # noqa: BLE001
                self.fail(str(e) if isinstance(e, Failed) else f"{f.__name__}: {e!r}")
        threading.Thread(target=guard, daemon=True).start()

    def fail(self, why):
        with self.lock:
            if not self.problem and not self.judged:  # what ends once the run is taken down is no finding
                self.problem = why
                self.log("FAILED:", why)

    def miss(self, what):
        with self.lock:
            if what not in self.missed:
                self.missed.append(what)
                self.log("NOT SEEN:", what)

    def sleeper(self):
        """Whether a machine is asleep, off or out of reach, so nothing that waits for the cluster counts its time. Unseen
        once it is given up: when its agent is no more, or AWAY seconds after its last word, but not while the load still runs."""
        for m in self.ms:
            if m.dead:
                raise Unseen(f"{m.name}'s agent is no more: {m.dead}")
            if self.phase != "running" and m.silence() > AWAY:
                raise Unseen(f"{m.name} has said nothing for {m.silence() / 60:.0f} min, {self.phase}")
        return any(m.asleep() for m in self.ms)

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
            return ["it does not answer" + (f"; start it: scripts/dev/{m.name}.sh up" if m.reach == "vm" else "") + (f": {r.stderr.decode(errors='replace').strip()[-200:]}" if r else "")]
        h = m.has = dict(l.split(" ", 1) for l in r.stdout.decode().splitlines() if " " in l)
        if not m.local:
            m.home, m.dir = h["home"], f"{h['home']}/{FOLDER}"
        h["priv"] = "root" if m.ours and h["root"] == "yes" else "userns" if h["userns"] == "yes" else "none"
        m.can_mount = h["priv"] != "none" and h["fuse"] == "yes"
        m.booted = time.time() - float(h["up"])  # by this machine's clock
        lacks = []
        if m.local and h["priv"] != "root":
            lacks.append("several nodes on one machine need sudo without a password, for their network namespaces")
        if h["uring"] == "9" or h["uring"] == "2" or h["uring"] == "1" and h["priv"] != "root":
            lacks.append("io_uring is off (kernel.io_uring_disabled)")
        need = (self.a.disk_gb + self.a.spare_gb) * (len(self.ms) if m.local else 1)
        for what, free, floor in (("its disk", h["free"], FLOOR), ("Windows' disk C:", h["windows"], WINDOWS)):
            if free != "-" and int(free) < need + floor:
                lacks.append(f"{free} GB free on {what}, {need + floor} wanted, of which {floor} stay free")
        if h["power"] == "battery":
            lacks.append("it runs on its battery: plug it in")
        if h["taken"] != "-":
            lacks.append(f"ports {h['taken']} are taken on 127.0.0.1")
        if h["left"] == "yes":
            lacks.append(f"an earlier run left {m.dir}: scripts/home-cluster.sh down")
        lacks += [f"no {t}" for t in ("python3", "systemd-run", "unshare") if h[t] == "-"]
        return lacks

    def check(self):
        """One table of what each machine can do; false when one cannot take part."""
        good, seen = shutil.disk_usage(BASE).free > 5 << 30, {}
        if not good:
            self.log(f"less than 5 GB free for the logs under {BASE}")
        ts = [threading.Thread(target=lambda m=m: seen.__setitem__(m.name, self.probe(m))) for m in self.ms]
        [t.start() for t in ts], [t.join() for t in ts]  # each ends with its ssh, after 40 s at most
        for m in self.ms:
            lacks = seen[m.name]
            good = good and not lacks
            h = getattr(m, "has", None)
            if h:
                how = {"root": "as root", "userns": "in a user namespace"}.get(h["priv"], "") if m.can_mount else ""
                no = "/dev/fuse is closed to its owner" if h["fuse"] == "no" else "it refuses user namespaces"
                self.log(f"{m.name}: {h['arch']}, Linux {h['kernel']}, {h['free']} GB disk and {int(h['avail']) / 1024:.1f} GB memory free; "
                         + (f"mounts {how}" if how else f"NO MOUNT, storage and voter only: {no}, see 'Before a run' in {PAGE}")
                         + ("; slow disk" if h["priv"] == "root" else "; no slow disk (needs root)")
                         + "".join(f"; no {t}, its load is left out" for t in ("git", "rsync", "fsx") if h[t] == "-") + ("; no go, its clones are not built" if h["go"] == "-" else ""))
                if h["priv"] != "root" and h["linger"] != "yes":
                    self.log(f"{m.name}: all ends there if its owner logs out while the link is down (no lingering, see {PAGE})")
                if h["windows"] != "-":
                    self.log(f"{m.name}: WSL's disk file on C: grows by up to {self.a.disk_gb + self.a.spare_gb} GB and stays so after the run; {PAGE} says how to shrink it")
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
        # Its cat ends with this controller, however that ends.
        self.kids.append(subprocess.Popen([res, "run", "--cpu", str(self.a.cpu), "--mem", "0", "--name", f"rock-solid home-cluster in {m.name}", "--",
                                           "sh", "-c", 'touch "$0"; exec cat', mark], stdin=subprocess.PIPE, stdout=subprocess.DEVNULL, start_new_session=True))
        self.wait_for(lambda: os.path.exists(mark), self.spare(), f"room for {m.name} in this machine's ledger", late=Unseen)

    def spare(self):
        """The seconds the start can still wait, for a run that ends in time; a ledger with room takes a moment too."""
        return max(120, self.a.limit - self.a.need - time.time())

    def wait_for(self, ready, seconds, what, every=2, late=Failed):
        end, told = time.monotonic() + seconds, time.monotonic() + 60
        while not ready():
            self.heed(what)
            if self.sleeper():
                end = max(end, time.monotonic() + min(seconds, HEAL))
            if time.monotonic() > end:
                raise late(f"no {what} after {seconds:.0f} s")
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
        for f in (f"{HERE}/{AGENT}", f"{HERE}/sqlite.py", f"{self.dir}/src.bundle"):
            shutil.copy(f, stage)
        until = int(self.a.limit - m.booted)  # in the machine's own uptime: its clock may be wrong, and it may wait for room
        with open(f"{stage}/agent.json", "w") as f:
            json.dump({"dir": m.dir, "unit": unit, "until": until, "dead_man": DEAD_MAN, "cpu": self.a.cpu,
                       "floors": {m.dir: FLOOR, **({"/mnt/c": WINDOWS} if m.has["windows"] != "-" else {})}}, f)
        d = shlex.quote(m.dir)
        tar = subprocess.run(["tar", "--no-xattrs", "-C", stage, "-cz", "."], stdout=subprocess.PIPE, check=True, env={**os.environ, "COPYFILE_DISABLE": "1"}).stdout
        shutil.rmtree(stage)
        m.text(f"mkdir -m 700 {d}")
        m.placed = True
        self.state()
        r = m.shell(f"tar -xz -C {d}" + (f" && cp {m.has['fsx']} {d}/bin/fsx" if m.has["fsx"] != "-" else ""), 600, tar)
        if r.returncode:
            raise Failed(f"{m.name}: {r.stderr.decode(errors='replace').strip()[-300:]}")
        root = m.has["priv"] == "root"
        cmd = ["systemd-run", "--quiet", "--scope", f"--unit={unit[:-6]}", "-p", f"MemoryMax={self.a.mem}G", "-p", "MemorySwapMax=0", "-p", f"CPUQuota={int(self.a.cpu * 100)}%",
               "-p", "CPUWeight=20", "-p", "IOWeight=20", "-p", "RuntimeMaxSec=@"]
        cmd = ["sudo", "-n", *cmd, f"--slice={m.has['slice']}"] if root else [cmd[0], "--user", *cmd[1:]]
        cmd.append("--")
        if m.local:
            cmd += ["nsenter", f"--net=/run/netns/{self.ns}-{m.i}"]
        if root:
            cmd += ["unshare", "--mount", "--propagation", "private"]
        elif m.has["priv"] == "userns":
            cmd += ["unshare", "-Urm", "--propagation", "private"]
        cmd += ["env", f"RS_HOME={m.home}", "python3", f"{m.dir}/{AGENT}", "agent", f"{m.dir}/agent.json"]
        # The end that needs nobody, for an agent that hangs too: counted when the scope starts, not when the ledger is asked.
        cmd = ["bash", "-c", "exec " + shlex.join(cmd).replace("=@", f"=$(({until + 1800} - $(cut -d. -f1 /proc/uptime)))")]
        if not m.local and m.has["res"] == "yes":
            # The ledger's capacity is the machine's share less what runs outside it, as boxrun.sh takes it.
            room = dev(f"dev_room {m.name}")
            cmd = ["bash", "-c", room + '\nexec python3 ~/runs/res run --cpu "$0" --mem "$1" --name "rock-solid home-cluster" -- "${@:2}"', str(self.a.cpu), str(self.a.mem), *cmd]
        m.text(f"setsid nohup {shlex.join(cmd)} >{d}/logs/agent.log 2>&1 </dev/null & echo started")
        self.wait_for(lambda: self.agent_up(m), self.spare(), f"room for {m.name}'s share in its ledger, or its agent", 5, Unseen)

    def agent_up(self, m):
        d = shlex.quote(m.dir)
        try:  # the brackets keep pgrep from finding the shell that asks
            r = m.shell(f"[ -S {d}/agent.sock ] && echo up || pgrep -f {d}/[a]gent.json >/dev/null || {{ echo its agent ended:; cat {d}/logs/agent.log; }}")
        except subprocess.TimeoutExpired:
            return False
        said = r.stdout.decode(errors="replace").strip()
        if said and said != "up":
            raise Failed(f"{m.name}: {said[-400:]}")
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
            caps = m.sure("caps")
            if caps["memory"] == "max":
                raise Failed(f"{m.name}: systemd does not hold its share of the memory")
            if caps["cpu"] == "max":
                self.log(f"{m.name}: systemd does not cap the cpu there, so all of it keeps to {self.a.cpu:g} of them")
            self.thread(m.clock)
            if not m.local:
                self.thread(m.hold_tunnel)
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
            if self.sleeper():
                end = time.monotonic() + HEAL
            if time.monotonic() > end:
                if damped or not re.search("flap damping holds|within flap_window", text):
                    raise Failed(f"{what} is not healthy after {time.monotonic() - began:.0f} s: status-last.txt")
                damped, end = True, end + FLAP
            time.sleep(5)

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
                    self.unrun.setdefault(n, []).append(m.name)
                    continue
                stop, env = f"{m.dir}/stop", {}
                if n == "git":
                    t = m.sh(f"python3 {AGENT} trybuild {m.has['go']} {shlex.quote(m.home)}", 900) if m.has["go"] != "-" else {"rc": 1, "out": "no Go"}
                    if t["rc"] == 0:
                        env = {"RS_HOME_GO": m.has["go"]}
                    else:
                        self.unbuilt.append(m.name)
                        self.log(f"{m.name}: cannot build Go here, so its git load only clones: {t['out'].strip()}")
                argv = (["bin/filehist", "run", "-dir", "mnt/w/hist", "-o", "w-hist.hist", "-client", str(m.i), "-stop", stop, "-seed", str(self.a.seed)] if n == "hist"
                        else [sys.executable if m.local else "python3", AGENT, "work", n, f"{m.dir}/mnt/w", m.name, stop, m.home])
                m.sure("start", name=f"w-{n}", argv=argv, env=env)
                m.offsets[f"w-{n}"] = 0

    def excused(self, m, began, text):
        """Whether a fault may fail this call: one on its own machine's mount since the turn began, less GRACE;
        for a lock another machine holds, one on any mount. Only a call that failed: no fault explains wrong bytes."""
        if WRONG.search(text) or not CALL.search(text):
            return False
        busy = "locked" in text or "busy" in text
        return any((f["on"] == m.name or busy) and f["kind"] in EIO_KINDS and (f["healed"] or time.time()) + GRACE >= began for f in self.faults)

    def resent(self, m, load, began, text):
        """Whether git's clone made a file twice as its session ended under it: the daemon answers a call in hand EIO, though it may have
        happened; git says nothing of that and makes the file again, which then exists. By the daemon's own word, not the clock."""
        errors = re.findall(r"error: (.*?)(?=\\n|$)", text)
        if load != "git" or "git clone" not in text or WRONG.search(text) or not errors or not all(re.fullmatch("unable to create file .*: File exists", e) for e in errors):
            return False
        r = m.sh(f"date +%s && rock-solid facts {20 + m.i} -nodes {m.port(CLIENT_ADMIN)} -kubectl none", 30)
        try:
            now, facts = r["out"].split("\n", 1)
            return any(x.get("previous_session") and int(now) - x["session_age_us"] / 1e6 >= began for x in json.loads(facts)["mounts"])
        except (ValueError, KeyError, TypeError):  # the daemon did not say
            return False

    def outage(self, m, began, ended):
        self.faults.append({"kind": "gone", "on": m.name, "at": began, "healed": ended, "planned": False})

    def watch(self):
        """Reads every machine each 5 s: a daemon gone unasked, wrong bytes, an error no fault explains or a silence ends the run."""
        silent = {}
        while not self.judged:
            for m in self.ms:
                held = [f for f in self.faults if f["on"] == m.name and (f["healed"] is None or f["healed"] > time.time() - HANG)]
                try:
                    r = m.ask("look", 30, offsets=m.offsets)
                except (Down, Failed) as e:
                    if isinstance(e, Failed):
                        self.fail(str(e))
                    if m.name not in silent and m.asleep():
                        silent[m.name] = {"kind": "gone", "on": m.name, "at": time.time() - SILENT, "healed": None, "planned": False}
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
        elif w := re.match(r"(\d{9,})\S* (.*)", line):
            again = self.resent(m, load, int(w[1]), w[2])
            if again:
                self.twice[m.name] += 1
                self.log(f"{m.name}: git made a file that existed already, as its session ended during the clone: excused")
            if again or self.excused(m, int(w[1]), w[2]):
                self.expected[f"{load} on {m.name}"] += 1
                with open(f"{self.dir}/expected.log", "a") as f:
                    f.write(f"{m.name} {load} {line}\n")
            else:
                self.fail(f"{m.name}: {load}: {w[2][:400]}: no fault explains that")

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
            while self.phase == "running" and self.sleeper():  # one machine's trouble at a time
                self.sleep(5)
            start = max(start, time.monotonic() - p["in"])
            if self.phase != "running" or self.stopping() or self.problem:
                return
            m = next(m for m in self.ms if m.name == p["on"])
            f = {"kind": p["kind"], "on": m.name, "at": time.time(), "healed": None, "planned": True}
            self.log(f"fault: {p['kind']} on {m.name} for {p['for']} s")
            self.faults.append(f)
            try:
                self.one(m, p, f)
            except Down:
                return  # the run is over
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
        self.thread(self.during, f)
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
        self.compare(mounts, "every machine up")
        if self.a.suite == "night":
            for m in mounts:
                acks = [f"{x.name}-w-sqlite.acked" for x in mounts]
                for f in acks:
                    self.push(m, f)
                self.log(f"SQLite from {m.name}:", self.must(m, f"python3 sqlite.py check mnt/w/db {' '.join(acks)}", 1200).strip().splitlines()[-1])
        # Each node's copy away in turn: what is read then has only the other two.
        for gone in self.ms:
            self.log(f"reading everything with {gone.name}'s storage node stopped")
            gone.resting = ("storage",)
            gone.sure("stop", 60, names=["storage"])
            self.compare(mounts, f"{gone.name}'s storage node stopped")
            gone.sure("restart", name="storage")
            time.sleep(2)
            gone.resting = ()
            self.healthy(f"the cluster after {gone.name}'s storage node came back")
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
        def read(m):
            digest = self.must(m, f"python3 {AGENT} tree {m.dir}/mnt/w", 1800).split()
            if self.a.suite == "night":
                for x in mounts:
                    self.push(m, f"{x.name}-w-small.acked")
                r = m.sh(f"python3 {AGENT} verify {m.dir}/mnt/w " + " ".join(f"{x.name}-w-small.acked" for x in mounts), 1800)
                if r["rc"]:
                    raise Failed(f"{m.name}, {how}: {r['out'].strip()[-600:]}")
            return digest
        pool = concurrent.futures.ThreadPoolExecutor()  # at once: a night's files take minutes a mount
        try:
            got = dict(zip([m.name for m in mounts], pool.map(read, mounts)))
        finally:
            pool.shutdown(wait=False, cancel_futures=True)  # the run's latest end waits for no read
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
        """Every load's record: without one of them the checks would judge less than was done, so each is there or named."""
        for m in self.ms:
            for f in [f for n, f in (("w-hist", "w-hist.hist"), ("w-small", "w-small.acked"), ("w-sqlite", "w-sqlite.acked")) if n in m.offsets]:
                for left in (2, 1, 0):
                    why = m.fetch(f"cat {shlex.quote(m.dir)}/{f}", f"{self.dir}/{m.name}-{f}")
                    if why and not left:
                        raise Unseen(f"{f} of {m.name}: {why}")
                    if not why:
                        break
                    time.sleep(10)

    def history(self):
        hosts = [f"{m.name}={self.dir}/{m.name}-w-hist.hist,{self.dir}/{m.name}.clock" for m in self.ms if "w-hist" in m.offsets]
        r = out(f"{self.dir}/filehist", "check", "-json", *hosts, timeout=1800)
        if r.returncode not in (0, 1):
            raise Failed(f"the history cannot be checked: {r.stderr.strip()}")
        self.hist = json.loads(r.stdout)
        with open(f"{self.dir}/history.json", "w") as f:
            f.write(r.stdout)
        if self.hist["break"]:
            raise Failed("the history breaks close-to-open: " + self.hist["break"])

    def evidence(self):
        """What explains a run without a pass: the operator's views and a support bundle, how each machine fares, then every log."""
        cli, awake = f"-nodes {self.admins} -kubectl none", [m for m in self.ms if not m.asleep()]
        if (self.problem or self.missed) and self.admins:
            for name, cmd in (("status.txt", "status"), ("status.json", "status -o json"), ("facts-diff.txt", "facts --diff"), ("audit.txt", "audit"), ("explain-pg.txt", "explain pg 1.0"),
                              ("bundle.txt", "support-bundle -no-redact -since 2h -o logs/bundle.tar.gz")):
                for m in awake:
                    try:
                        r = m.ask("sh", 75, script=f"rock-solid {cmd} {cli}", timeout=60)
                    except (Down, Failed):
                        continue
                    with open(f"{self.dir}/{name}", "w") as f:
                        f.write(r["out"])
                    break
            # A starved node misses its heartbeats, and one past its cap of memory dies with -9: so its share's use, and whether its mount still reads.
            for m in awake:
                try:
                    r = m.ask("sh", 90, timeout=80, script=f"""rock-solid explain disk {m.i} {cli} | grep -v '^raw' | head -25
                        c=/sys/fs/cgroup$(sed -n 's/^0:://p' /proc/self/cgroup); grep -hE 'usage_usec|throttled|oom_kill ' $c/cpu.stat $c/memory.events | tr '\\n' ' '; echo
                        for k in cpu io memory; do echo "$k $(grep some $c/$k.pressure)"; done; uptime
                        [ ! -d mnt/w ] || {{ f=$(timeout 10 find mnt/w -type f -size +0 | head -1); timeout 20 dd if="$f" of=/dev/null iflag=direct bs=4k count=1 2>&1 | tail -1; echo "a direct read of $f: exit ${{PIPESTATUS[0]}}"; }}
                        tail -n 15 logs/storage.log""")
                    with open(f"{self.dir}/machine-{m.name}.txt", "w") as f:
                        f.write(r["out"])
                except (Down, Failed):
                    pass
        if self.problem:
            for m in awake:
                try:
                    m.ask("signal", 30, sig=signal.SIGQUIT, names=["ctl", "storage", "client"])  # each prints its goroutines as it ends
                except (Down, Failed):
                    pass
            time.sleep(3)

    def print_logs(self):
        """Every daemon's log, recorder and support bundle, packed into the output: a hosted runner's disk goes away with it.
        Only for nodes of one machine, as that output is public. Too long, it goes without the bundle, then the older recorders, then all."""
        keep = [f for f in sorted(os.listdir(self.dir)) if f.endswith((".txt", ".json", ".log"))] + [f"{m.name}/logs" for m in self.ms if os.path.isdir(f"{self.dir}/{m.name}/logs")]
        newer = time.strftime("%F %T", time.localtime(time.time() - 1500))
        for less in ([], ["bundle.tar.gz"], ["bundle.tar.gz", "rec-client", newer], ["bundle.tar.gz", "rec-*"], ["logs"]):
            less = [f"--newer-mtime={x}" if x == newer else f"--exclude={x}" for x in less]
            packed = subprocess.run(["tar", "-cJ", *less, "-C", self.dir, *keep], stdout=subprocess.PIPE, check=False).stdout
            if len(packed) <= PRINTED:
                break
        text = base64.b64encode(packed).decode()
        say(f"==== logs, {len(packed) >> 10} KiB, {' '.join(less) or 'whole'}; unpack: sed -n '/^==== logs,/,/^==== logs end/p' OUTPUT | grep -v '^====' | base64 -d | tar -xJ")
        say("\n".join(text[i:i + 4000] for i in range(0, len(text), 4000)))
        say("==== logs end")

    def down(self):
        """Every log fetched, then everything ended and removed, but for a failed run's folders, whose disks `rock-solid inspect` reads,
        and one whose logs did not come: those stay until `down`."""
        for m in self.ms:
            if m.cut:
                m.set_cut(False)
            if m.placed:
                try:
                    m.ask("quit", 60)
                except (Down, Failed):
                    pass
        self.over = True
        for m in self.ms:
            for p in (m.tunnel, m.link):
                if p and p.poll() is None:
                    p.kill()
        for m in self.ms:
            if not m.placed:
                continue
            why = m.save_logs()
            if why:
                self.miss(f"the logs of {m.name}: {why}")
            said, done = m.clean(self.a.wipe or not self.problem and not why)
            self.log(f"{m.name}: {said}" + ("" if done else "; NOT CLEAN: `scripts/home-cluster.sh down` once it answers"))
        if self.ms[0].local:
            drop_netns(self.ns, self.ms)
        for k in self.kids:
            k.terminate()

    def verdict(self):
        done = [f for f in self.faults if f["planned"]]
        took = [f for f in done if not f["kind"].startswith("none")]
        if not took and "any planned fault" not in self.missed:
            self.missed.append("any planned fault")
        gone = {m.name: m.gone for m in self.ms if m.gone > AWAY}
        idle = [k for m in self.ms if m.mount for k in (f"{n[2:]} on {m.name}" for n in m.offsets) if not self.oks[k] and not k.startswith(("hist", "sqlite"))]
        h = self.hist
        acked = lambda m: f"{self.dir}/{m.name}-w-sqlite.acked"
        idle += [f"sqlite on {m.name}" for m in self.ms if h and "w-sqlite" in m.offsets and not (os.path.exists(acked(m)) and os.path.getsize(acked(m)))]
        blind = [f"{m.name}'s history holds {h['per_host'].get(m.name, 0)} operations and {h['held'].get(m.name, 0)} reads held to another machine's close: too few to judge it"
                 for m in self.ms if h and "w-hist" in m.offsets and min(h["per_host"].get(m.name, 0), h["held"].get(m.name, 0)) < FEW]
        if self.problem:
            word = "FAILED"
        elif gone or idle or blind or self.missed or h is None:
            word = "INCOMPLETE, no pass"
        else:
            word = "PASSED"
        lines = [f"==== home-cluster {self.a.suite}: {word}; {len(took)} of {len(self.planned)} planned faults; {(time.time() - self.began) / 60:.0f} min on {', '.join(m.name for m in self.ms)}, seed {self.a.seed}"]
        lines += [f"  why: {self.problem}"] if self.problem else []
        for f in ("status.txt", "explain-pg.txt", *(f"machine-{m.name}.txt" for m in self.ms)):  # the logs may be on a machine that goes away
            if self.problem and os.path.exists(f"{self.dir}/{f}"):
                lines += [f"  {f}:"] + ["    " + l[:300] for l in open(f"{self.dir}/{f}").read().splitlines()[:150]]
        lines += [f"  not seen: {x}" for x in self.missed + blind + ([] if h else ["the histories: they were not checked"])]
        lines += [f"  {n} was gone {s / 60:.0f} min" for n, s in gone.items()] + [f"  no round of {k}" for k in idle]
        bare = [m.name for m in self.ms if not m.mount]
        lines.append(f"  mounts: {', '.join(m.name for m in self.ms if m.mount) or 'none'}" + (f"; NONE ON {', '.join(bare)}" if bare else ""))
        lines += [f"  LEFT OUT: {n} on {', '.join(on)}, which cannot run it" for n, on in self.unrun.items()]
        lines += [f"  NO GO BUILD ON {', '.join(self.unbuilt)}: the git load only cloned there"] if self.unbuilt else []
        lines.append(f"  faults: {len(done)}" + (" (" + ", ".join(f"{k} {n}" for k, n in collections.Counter(f["kind"] for f in done).items()) + ")" if done else "")
                     + f"; slowest back to healthy: {max([f.get('healthy', 0) for f in done], default=0)} s; unplanned outages: {len(self.faults) - len(done)}")
        lines.append("  rounds: " + (", ".join(f"{k} {n}" for k, n in sorted(self.oks.items())) or "none counted") + f"; calls a fault failed, as it may: {sum(self.expected.values())}")
        lines += [f"  EXCUSED: git's \"File exists\" on {n}, {k} times, each in a clone during which that machine's session ended" for n, k in self.twice.items()]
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
        say("\n".join(lines))
        return {"P": 0, "F": 1, "I": 3}[word[0]]

    def go(self):
        def late(*_):
            raise Unseen(f"what was left {LAST // 60} min before the run's latest end ({self.phase})")
        signal.signal(signal.SIGALRM, late)
        signal.alarm(max(1, int(self.a.limit - LAST - time.time())))
        try:
            self.log(f"the run ends at {time.strftime('%H:%M, %F', time.localtime(self.a.limit))} at the latest"
                     + ("" if self.ms[0].local else ". Plug each laptop in and leave its lid open. Before you take one away: scripts/home-cluster.sh down"))
            if not self.check():
                raise Failed("a machine cannot take part, see above")
            self.planned = plan = self.plan()
            with open(f"{self.dir}/plan.json", "w") as f:
                json.dump(plan, f, indent=1)
            self.up()
            self.thread(self.watch)
            for p in plan:
                self.log(f"planned: at {p['in'] // 60}:{p['in'] % 60:02} {p['kind']} on {p['on']} for {p['for']} s")
            self.loads()
            self.ends = time.time() + self.a.minutes * 60
            self.state("running")
            self.log(f"the load runs until {time.strftime('%F %T', time.localtime(self.ends))}")
            self.thread(self.trouble, plan)
            self.sleep(self.a.minutes * 60)
            if self.stopping() and self.ends - time.time() > 5:
                self.miss(f"the whole load: it was stopped {(self.ends - time.time()) / 60:.0f} min early")
            self.phase = "stopping the load"  # no further fault begins; stopped early, a run is still checked
            self.wait_for(lambda: self.problem or not any(f["healed"] is None and f["planned"] for f in self.faults), 900, "heal of the last fault")
            if not self.problem:
                self.finish()
        except KeyboardInterrupt:
            self.fail("interrupted")
        except Unseen as e:
            self.miss(str(e))
        except Exception as e:  # noqa: BLE001 - whatever it is, the machines are cleaned and a verdict is given
            self.fail(str(e) if isinstance(e, Failed) else repr(e))
        for s in (signal.SIGINT, signal.SIGTERM, signal.SIGHUP, signal.SIGALRM):
            signal.signal(s, signal.SIG_IGN)
        self.judged = True
        for m in self.ms:
            m.gone += m.silence() if m.asleep() else 0
        self.state("collecting the logs")
        for step in (self.evidence, self.down):
            try:
                step()
            except Exception as e:  # noqa: BLE001
                self.miss(f"{step.__name__}: {e!r}")
        rc = self.verdict()
        if rc and (self.ms[0].local and os.environ.get("GITHUB_ACTIONS") or os.environ.get("RS_HOME_PRINT")):
            self.print_logs()
        self.state("over: " + ("failed" if rc == 1 else "incomplete" if rc else "passed"))
        return rc


def drop_netns(ns, ms):
    for n in [*(m.i for m in ms), "hub"]:
        out("sudo", "-n", "ip", "netns", "del", f"{ns}-{n}")


def run_state(d):
    """A run's state with whether its controller lives; None for a folder without one."""
    try:
        s = json.load(open(f"{d}/state.json"))
    except (OSError, ValueError):
        return None
    # Its controller holds the lock until it ends, however it ends; a number in a file may be another process's by now.
    try:
        with open(f"{d}/lock") as f:
            fcntl.flock(f, fcntl.LOCK_EX | fcntl.LOCK_NB)
        s["alive"] = False
    except BlockingIOError:
        s["alive"] = True
    except OSError:
        s["alive"] = False
    s["over"] = s["phase"].startswith("over")
    return s


def runs():
    """Every run's folder and state, the newest last."""
    all = [(f"{BASE}/{d}", s) for d in sorted(os.listdir(BASE)) if d.startswith("run.") and (s := run_state(f"{BASE}/{d}"))] if os.path.isdir(BASE) else []
    return all or sys.exit("home-cluster: no run here")


def status(_):
    d, s = runs()[-1]
    print(f"{s['suite']} on {s['hosts']}: {s['phase']}, {(time.time() - s['began']) / 60:.0f} min in" + (f", load ends {time.strftime('%T', time.localtime(s['ends']))}" if s["ends"] else ""))
    if not s["alive"] and not s["over"]:
        print(f"ALARM: the controller stopped {(time.time() - s['at']) / 60:.0f} min ago without a verdict: that is no pass. `home-cluster.sh down` cleans up.")
    for n, m in s["machines"].items():
        print(f"  {n}: last heard {m['silent']} s before {time.strftime('%T', time.localtime(s['at']))}; " + (", ".join(f"{w} {a} s ago" for w, a in m["work"].items()) or "no load"))
    print(f"  faults so far: {len(s['faults'])}" + "".join(f"\n  ALARM {a}" for a in s["alarms"]))
    for f in ("status-last.txt", "verdict.txt"):
        if os.path.exists(f"{d}/{f}"):
            print(open(f"{d}/{f}").read().rstrip())
    return 0


def down(a):
    """Ends a live run through its controller, then removes what runs left on their machines, the logs fetched first."""
    d, s = runs()[-1]
    said = None
    while s["alive"] and not s["over"]:
        open(f"{d}/stop", "a").close() if not said else None
        if s["phase"] != said:
            said = s["phase"]
            print(f"the running controller was asked to stop, check and clean up; it is {said}", flush=True)
        time.sleep(3)
        s = run_state(d)
    rc, seen = 0, set()
    for d, s in reversed(runs()):  # what lies on a machine is the newest run's that placed something there
        ms = [Machine(i + 1, n, argparse.Namespace(dir=d)) for i, n in enumerate(s["hosts"].split())]
        left = [m for m in ms if m.name in s["placed"] and m.name not in seen and not os.path.exists(f"{d}/clean-{m.name}")]
        seen |= {m.name for m in ms if m.name in s["placed"] and not m.local}
        for m in left:
            there = m.fetch(f'[ ! -e "{m.dir}" ] || echo yes', f"{d}/left", 60)
            why = there or open(f"{d}/left").read() and m.save_logs()
            if why and not a.wipe:
                print(f"{m.name}: {'no answer' if there else 'its folder stays, as its logs were not fetched (`down --wipe` removes them unseen)'}: {why}")
                rc = 1
                continue
            text, done = m.clean(True)
            print(f"{m.name}: {text}")
            rc = rc or not done
        if left:
            print(f"logs: {d}")
        if ms[0].local and left:
            drop_netns(s["ns"], ms)
    if not rc:
        print("nothing of any run is left on its machines")
    return int(rc)


def clock(text):
    """The next HH:MM, as a time."""
    t, now = time.strptime(text, "%H:%M"), time.localtime()
    at = lambda day: time.mktime((now.tm_year, now.tm_mon, now.tm_mday + day, t.tm_hour, t.tm_min, 0, 0, 0, -1))
    return at(0) if at(0) > time.time() else at(1)


def times(a):
    """What the run needs, and its latest end; Failed when it cannot end by then."""
    a.need = a.minutes * 60 + REST[a.suite]
    by = a.by or (clock("07:00") if a.suite == "night" and not a.hosts.startswith("local") else None)
    a.limit = by or time.time() + a.need + ROOM
    if a.limit < time.time() + a.need:
        raise Failed(f"the run needs {a.need / 3600:.1f} hours and would not end by {time.strftime('%H:%M', time.localtime(a.limit))}: give a later --by HH:MM or fewer --minutes")


def main():
    p = argparse.ArgumentParser(prog="scripts/home-cluster.sh")
    p.add_argument("command", choices=["check", "run", "status", "down"])
    p.add_argument("suite", nargs="?", choices=["short", "night"], default="short")
    p.add_argument("--hosts", default=os.environ.get("RS_HOME_HOSTS", "rs-ci lap lap2"))
    p.add_argument("--minutes", type=float)
    p.add_argument("--seed", type=int, default=int(time.time()))
    p.add_argument("--faults", default="")
    p.add_argument("--every", type=lambda s: tuple(map(float, s.split("-"))), default=(10, 20))
    p.add_argument("--cpu", type=float)
    p.add_argument("--mem", type=float)
    p.add_argument("--disk-gb", type=int)
    p.add_argument("--spare-gb", type=int, default=7)
    p.add_argument("--by", type=clock)
    p.add_argument("--wipe", action="store_true")
    a = p.parse_args()
    if a.command in ("status", "down"):
        return {"status": status, "down": down}[a.command](a)
    local = a.hosts.startswith("local")
    a.minutes = a.minutes or {"short": 30, "night": 480}[a.suite]
    a.cpu, a.mem = a.cpu or (1 if local else 2), a.mem or (2 if local else 3)
    a.disk_gb = a.disk_gb or (4 if a.suite == "short" else 12)
    os.makedirs(BASE, exist_ok=True)
    try:
        if a.command != "check" and any(s["alive"] and not s["over"] for d in os.listdir(BASE) if (s := run_state(f"{BASE}/{d}"))):
            raise Failed("a run is under way: scripts/home-cluster.sh status")
        if a.command == "run":
            times(a)
        r = Run(a)
        if a.command == "check":
            ok = r.check()
            shutil.rmtree(r.dir)
            return 0 if ok else 1
        r.state()
        for s in (signal.SIGTERM, signal.SIGHUP):
            if signal.getsignal(s) != signal.SIG_IGN:  # as nohup leaves it
                signal.signal(s, lambda *_: signal.raise_signal(signal.SIGINT))
        return r.go()
    except Failed as e:
        print("home-cluster:", e, file=sys.stderr)
        return 2


if __name__ == "__main__":
    sys.exit(main())
