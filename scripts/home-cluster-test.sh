#!/bin/bash
# home-cluster-test.sh: scripts/home-cluster.py's own test, without a cluster: the faults' schedule, which
# errors a fault excuses, what the acknowledged files owe, the verdict, an agent over its link, and a run
# whose machines, links and clocks fail it: it ends by itself, passes nothing it did not see, stops nothing of others.
set -euo pipefail
cd "$(dirname "$0")"
work=$(mktemp -d /tmp/rs-hct.XXXXXX) # short: a Unix socket's path holds about 100 bytes
trap 'rm -rf "$work"' EXIT
RS_HOME_BASE=$work/base PYTHONDONTWRITEBYTECODE=1 python3 - "$work" >"$work/out" 2>&1 <<'PY' || { cat "$work/out"; exit 1; }
import contextlib, fcntl, importlib.util, io, json, os, shutil, signal, subprocess, sys, tempfile, threading, time, types

def load(name):
    spec = importlib.util.spec_from_file_location("hc", name)
    m = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(m)
    return m
hc, on_machine = load("home-cluster.py"), load("home-cluster-agent.py")
work = sys.argv[1]

def run(suite="night", **kw):
    a = dict(suite=suite, hosts="local local local", minutes=480, seed=7, faults="", every=(10, 20), wipe=False, need=0, limit=time.time() + 9999, disk_gb=4, spare_gb=7)
    hc.BASE = tempfile.mkdtemp(dir=work, prefix="b")  # a run is named by its second, and a thread of the last one may still write
    r = hc.Run(types.SimpleNamespace(**{**a, **kw}))
    for m, priv in zip(r.ms, ("root", "none", "userns")):
        m.has, m.can_mount, m.mount = {"priv": priv}, priv != "none", priv != "none"
    return r

# Every kind on every machine it fits comes before one comes twice, the same for the same seed.
r = run()
plan = r.plan()
fits = 4 * 3 + 2 + 1
first = [(p["kind"], p["on"]) for p in plan[:fits]]
assert len(set(first)) == fits and ("kill-client", "m2") not in first and ("slow-disk", "m1") in first, first
assert plan == r.plan() and plan[-1]["in"] < 480 * 60
short = run("short", minutes=10).plan()
assert [p["kind"] for p in short] == ["kill-storage"] and short[0]["in"] == 240, short

# A fault excuses the errors of its own machine's mount, until a while after it healed; a lock's anywhere.
now = int(time.time())
r.faults = [{"kind": "cut", "on": "m1", "at": now - 400, "healed": now - 300, "planned": True},
            {"kind": "kill-storage", "on": "m3", "at": now - 20, "healed": None, "planned": True}]
m1, _, m3 = r.ms
assert r.excused(m1, now - 350, "Input/output error") and r.excused(m1, now - 250, "Input/output error")
assert not r.excused(m1, now - 100, "Input/output error"), "an error long after the heal"
assert not r.excused(m3, now - 10, "Input/output error"), "a storage node's kill fails no call"
assert not r.excused(m3, now - 350, "Input/output error") and r.excused(m3, now - 350, "database is locked")
for bad, line in ((False, f"{now - 350} round 3: Input/output error"), (True, f"{now} round 4: Input/output error"), (True, "BAD bytes")):
    r.problem = None
    r.line(m1, "git", line)
    assert bool(r.problem) == bad, line

# No fault excuses wrong bytes, nor a tool's failure that names no call's error.
for said, bad in (("bin/fsx -q f exits 110: 'READ BAD DATA: offset = 0x1000, size = 0x200'", True), ("git -C src fsck --strict exits 1: 'error: sha1 mismatch for ./objects/ab/cd'", True),
                  ("git fsck exits 1: 'error: object file x is corrupt: Input/output error'", True), ("rsync -a a b exits 23: 'failed verification -- update discarded'", True),
                  ("[Errno 2] No such file or directory: 'small-m1-3/tmp'", True), ("git clone exits 128: 'fatal: write error: Input/output error'", False), ("go build exits 1: 'read x.go: input/output error'", False)):
    r.problem = None
    r.line(m1, "x", f"{now - 350} round 3: {said}")
    assert bool(r.problem) == bad, said

# git's "File exists" is excused only in a clone, and only when the daemon says that its session ended while that clone ran.
exists = "round 3: git clone -q src.bundle /m/git-m1-3/src exits 128: 'error: unable to create file a/b.sh: File exists\\nfatal: unable to checkout working tree\\n'"
def twice(load="git", said=exists, rc=0, **mount):
    r.problem, r.twice = None, type(r.twice)()
    facts = json.dumps({"mounts": [{"volume": 1, "session_age_us": 60_000_000, "previous_session": 1, **mount}]})
    m1.sh = lambda script, timeout: {"rc": rc, "out": f"{now}\n{facts if not rc else 'no answer'}"}
    r.line(m1, load, f"{now - 100} {said}")
    del m1.sh
    assert bool(r.problem) == (not r.twice["m1"]), r.problem
    return r.twice["m1"]
faults, r.faults = r.faults, []
assert twice() == 1
assert not twice(session_age_us=110_000_000), "the session ended before the clone"
assert not twice(previous_session=0) and not twice(rc=1) and not twice(load="rsync")
assert not twice(said=exists.replace("File exists", "No such file or directory"))
assert not twice(said=exists.replace("'error: ", "'error: unable to create file a/c.sh: Permission denied\\nerror: "))
assert not twice(said=exists.replace("fatal: ", "error: sha1 mismatch\\nfatal: "))
r.faults = faults

# A removal frees its directory's files, and a line cut short acknowledges nothing.
with open(f"{work}/acked", "w") as f:
    f.write("+ a-1/0 aa\n+ a-10/0 bb\n- a-1\n+ a-2/0 c")
assert on_machine.owed([f"{work}/acked"]) == {"a-10/0": "bb"}

# What a tool says of wrong bytes in the middle of a long output is seen, near a fault too.
def once(i):
    open(f"{work}/enough", "w").close()
    raise subprocess.CalledProcessError(1, ["git", "fsck"], b"dangling blob x\n" * 200 + b"error: sha1 mismatch for ./objects/ab/cd\n" + b"dangling blob y\n" * 200 + b"Input/output error\n")
with contextlib.redirect_stdout(io.StringIO()) as o:
    on_machine.rounds(f"{work}/enough", once)
r.problem, r.faults[0]["healed"] = None, now
r.line(m1, "git", o.getvalue().strip())
assert "no fault explains" in (r.problem or ""), o.getvalue()

# The verdict: a machine long away, a load that did nothing or a plan of faults of which none took hold is no pass.
def verdict(**kw):
    r = run()
    r.planned, r.unrun = [{}] * 3, {"fsx": ["m1", "m3"]}
    r.faults, r.hist = [{"kind": k, "on": "m1", "at": now, "healed": now, "planned": True} for k in ("cut", "none (slow-disk refused)")], {"ops": 900, "per_host": {"m1": 500, "m3": 400}, "held": {"m1": 200, "m3": 200}, "reads": 1, "cross_reads": 1, "closes": 1, "unended": 0, "widened_ms": 1, "break": "", "stalls": []}
    for m in (r.ms[0], r.ms[2]):
        m.offsets = {"w-hist": 0, "w-git": 0}
        r.oks[f"git on {m.name}"] = 3
    for k, v in kw.items():
        v(r)
    return r.verdict()
with contextlib.redirect_stdout(io.StringIO()) as o:
    assert verdict() == 0
assert "PASSED; 1 of 3 planned faults;" in o.getvalue().splitlines()[0] and "LEFT OUT: fsx on m1, m3" in o.getvalue(), o.getvalue()
assert verdict(refused=lambda r: r.faults.pop(0)) == 3 and verdict(calm=lambda r: r.faults.clear()) == 3, "a run without a fault passed"
assert verdict(away=lambda r: setattr(r.ms[1], "gone", 700)) == 3
assert verdict(idle=lambda r: r.oks.pop("git on m3")) == 3
assert verdict(few=lambda r: r.hist["per_host"].update(m3=2)) == 3
assert verdict(blind=lambda r: r.hist["held"].pop("m3")) == 3, "a clock that told nothing"
assert verdict(unseen=lambda r: r.miss("m2's logs")) == 3
assert verdict(unchecked=lambda r: setattr(r, "hist", None)) == 3
assert verdict(bad=lambda r: (r.miss("y"), r.fail("x"))) == 1

# `down` as the load begins: every check passes, but the run saw no trouble and not its load.
r = run("short", minutes=30)
r.check, r.up, r.watch, r.evidence, r.down = lambda: True, lambda: None, lambda: None, lambda: None, lambda: None
r.finish = lambda: setattr(r, "hist", {"ops": 900, "per_host": {"m1": 500}, "held": {"m1": 500}, "reads": 1, "cross_reads": 1, "closes": 1, "unended": 0, "widened_ms": 1, "break": "", "stalls": []})
r.loads = lambda: open(f"{r.dir}/stop", "w").close()
assert r.go() == 3 and r.missed == ["the whole load: it was stopped 30 min early", "any planned fault"], r.missed

# The latest end comes in the middle of the checks: they are left, the machines cleaned.
r, did = run("short", minutes=0, limit=time.time() + hc.LAST + 2), []
r.check, r.up, r.watch, r.loads, r.evidence, r.down = lambda: True, lambda: None, lambda: None, lambda: None, lambda: None, lambda: did.append("down")
r.finish = lambda: time.sleep(30)
assert r.go() == 3 and did == ["down"] and "latest end" in r.missed[0], r.missed
for s in (signal.SIGINT, signal.SIGTERM, signal.SIGHUP):  # a run's end ignores them, and what is started later inherits that
    signal.signal(s, signal.default_int_handler if s == signal.SIGINT else signal.SIG_DFL)

# Every mount reads the same tree, or the run fails.
r = run("short")
trees = {"m1": "aa 5", "m2": "aa 5", "m3": "aa 5"}
r.must = lambda m, script, timeout: trees[m.name]
r.ms[0].sh = r.ms[1].sh = r.ms[2].sh = lambda *a: {"rc": 0, "out": ""}
r.compare(r.ms, "every machine up")
trees["m2"] = "bb 5"
try:
    r.compare(r.ms, "every machine up")
    raise SystemExit("two trees that differ passed")
except hc.Failed as e:
    assert "different trees" in str(e), e

# A run starts only when it can end in time; a night's time is 07:00 where laptops take part.
def times(suite, minutes, by=None, hosts="a b c"):
    a = types.SimpleNamespace(suite=suite, minutes=minutes, by=by, hosts=hosts)
    hc.times(a)
    return a.limit
assert time.localtime(times("night", 1))[3:5] == (7, 0) or time.localtime().tm_hour in (5, 6)
assert times("short", 30, now + 3700) == now + 3700 and times("night", 480, hosts="local local local") > now + 9 * 3600
assert 0 < hc.clock("07:00") - time.time() <= 25 * 3600 and time.localtime(hc.clock("07:00"))[3:5] == (7, 0)
try:
    raise SystemExit(f"a night that cannot end in time starts: {times('night', 480, now + 8 * 3600)}")
except hc.Failed as e:
    assert "10.0 hours" in str(e), e

# Who takes part: a laptop on its battery or short of room on Windows' disk does not, and nothing is root on one.
def supply(name, **files):
    os.makedirs(f"{work}/power/{name}", exist_ok=True)
    for k, v in files.items():
        open(f"{work}/power/{name}/{k}", "w").write(v + "\n")
def power():
    p = subprocess.run(["bash", "-c", hc.PROBE % ("/nonexistent", "")], env={**os.environ, "RS_HOME_POWER": f"{work}/power"}, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, text=True).stdout
    assert int(p.split("\nfree ")[1].split()[0]) >= 0, p
    return p.split("\npower ")[1].split()[0]
assert power() == "mains", "a machine without a battery"
supply("BAT0", type="Battery", status="Discharging")
assert power() == "battery"
supply("AC", type="Mains", online="1")
assert power() == "mains"
supply("AC", online="0")
supply("BAT0", status="Not charging")
supply("mouse", type="Battery", status="Discharging", scope="Device", online="1")
assert power() == "mains", "a mouse's battery"
def lacks(**kw):
    r = run()
    m = r.ms[0]
    m.local, m.reach, m.ours = False, "lent", False
    said = {"arch": "x86_64", "home": "/h", "kernel": "7", "root": "yes", "userns": "yes", "fuse": "yes", "uring": "0", "free": 99, "windows": "-", "up": 5, "power": "mains", "left": "no", "taken": "-",
            "python3": "x", "systemd-run": "x", "unshare": "x", "slice": "x", **kw}
    m.shell = lambda *a: types.SimpleNamespace(stdout="".join(f"{k} {v}\n" for k, v in said.items()).encode(), stderr=b"")
    return r.probe(m), m.has["priv"]
assert lacks() == ([], "userns") and lacks(userns="no") == ([], "none")
assert "battery" in lacks(power="battery")[0][0] and "Windows' disk C:, 26 wanted" in lacks(windows=25)[0][0] and lacks(windows=26)[0] == [] and "its disk, 16" in lacks(free=15)[0][0]

# An agent over its link: a process started, killed, started again, its log read, and nothing left.
r = run()
m = r.ms[0]
os.makedirs(f"{m.dir}/logs")
shutil.copy(hc.AGENT, m.dir)
conf = {"dir": m.dir, "unit": "none", "until": on_machine.uptime() + 60, "dead_man": 60, "cpu": 1, "floors": {m.dir: 0}}
json.dump(conf, open(f"{m.dir}/agent.json", "w"))
agent = subprocess.Popen([sys.executable, f"{m.dir}/{hc.AGENT}", "agent", f"{m.dir}/agent.json"])
try:
    r.wait_for(lambda: os.path.exists(f"{m.dir}/agent.sock"), 20, "agent", 0.05)
    assert os.stat(f"{m.dir}/agent.sock").st_mode & 0o777 == 0o600, "another user of the machine may run commands"
    m.connect()
    r.wait_for(lambda: m.link, 10, "link", 0.05)
    p = m.sure("ping")
    assert p["sent"] <= p["raw"] <= p["at"], p
    m.sure("start", name="w-x", argv=["sh", "-c", "echo ok 1; echo cut; printf half; exec sleep 60"])
    time.sleep(0.5)
    look = m.sure("look", offsets={"w-x": 0})
    assert look["procs"] == {"w-x": None} and look["logs"]["w-x"]["text"] == "ok 1\ncut\n", look
    for _ in range(20):  # a kill for 0 s: the restart right after it starts the next one
        m.sure("signal", sig=signal.SIGKILL, names=["w-x"])
        m.sure("restart", name="w-x")
        assert m.sure("look", offsets={})["procs"] == {"w-x": None}, "a restart right after a kill started nothing"
    m.sure("signal", sig=signal.SIGKILL, names=["w-x"])
    assert m.sure("look", offsets={})["procs"] == {"w-x": -9}
    m.sure("restart", name="w-x")
    assert m.sure("look", offsets={})["procs"] == {"w-x": None}
    assert m.sh("echo hi; exit 3")["rc"] == 3 and m.sh("sleep 5", 1)["rc"] == 124
    try:
        m.sure("start", name="no", argv=["/nonexistent"])
        raise SystemExit("a command that is not there started")
    except hc.Failed:
        pass
    m.link.kill()  # a dropped link comes back by itself
    time.sleep(0.2)
    assert m.sure("ping")["raw"] > p["raw"]
    m.sure("quit")
    assert agent.wait(10) == 0
    # Its end is told from a link that dropped, so nothing waits for it.
    r.phase = "running"
    try:
        m.sure("ping")
        raise SystemExit("an agent that ended answered")
    except hc.Unseen as e:
        assert "agent is no more: it was told to end" in str(e), e
    r.over = True
finally:
    agent.kill()

# An agent left alone ends its daemons by itself: no controller, the latest end or a full disk; and a load that a kill cannot
# end, as one that waits for a mount in the kernel, holds up nothing. Only the test's own process ends it.
alone = """import importlib.util, json, os, subprocess, sys
spec = importlib.util.spec_from_file_location("a", sys.argv[1])
a = importlib.util.module_from_spec(spec)
spec.loader.exec_module(a)
class Stuck:
    pid = 1 << 30
    poll = lambda self: None
    def wait(self, t=None):
        raise subprocess.TimeoutExpired("w-git", t)
g = a.Agent(json.loads(sys.argv[2]))
g.start("storage", ["sh", "-c", "trap '' TERM; while :; do sleep 1; done"] if sys.argv[3] == "deaf" else ["sleep", "60"])
print(g.procs["storage"].pid, flush=True)
g.procs["w-git"] = Stuck()
if sys.argv[3] == "broken":
    a.socket.socket.accept = lambda s: [][0]
g.serve()
"""
# They end while the rest runs, and are looked at last.
ends = {"dead_man": "no controller", "until": "latest end", "floors": "GB are free", "broken": "the agent failed", "deaf": "no controller"}
left = {}
for how in ends:
    d = f"{work}/{how}"
    os.makedirs(f"{d}/logs")
    c = {**conf, "dir": d, **{"dead_man": {"dead_man": 1}, "until": {"until": 0}, "floors": {"floors": {d: 1 << 30}}, "deaf": {"dead_man": 1}}.get(how, {})}
    left[how] = subprocess.Popen([sys.executable, "-c", alone, hc.AGENT, json.dumps(c), how], stdout=subprocess.PIPE, text=True)

# The logs a hosted runner prints come back out of its output by the command printed with them.
os.makedirs(f"{r.dir}/{m.name}/logs/rec-storage", exist_ok=True)
blob = os.urandom(9000)
open(f"{r.dir}/{m.name}/logs/rec-storage/x.trace", "wb").write(blob)
with contextlib.redirect_stdout(io.StringIO()) as o:
    print("before")
    r.print_logs()
    print("after")
os.makedirs(f"{r.dir}/unpacked")
open(f"{r.dir}/unpacked/out", "w").write(o.getvalue())
cmd = o.getvalue().split("unpack: ")[1].splitlines()[0].replace("OUTPUT", "out")
subprocess.run(["bash", "-c", cmd], cwd=f"{r.dir}/unpacked", check=True)
assert open(f"{r.dir}/unpacked/{m.name}/logs/rec-storage/x.trace", "rb").read() == blob

# Logs too long to print go without the recorders, not without a word.
with open(f"{r.dir}/{m.name}/logs/rec-storage/x.trace", "wb") as f:
    f.write(os.urandom(1 << 20))
hc.PRINTED = 1 << 20
with contextlib.redirect_stdout(io.StringIO()) as o:
    r.print_logs()
assert "==== logs end" in o.getvalue() and len(o.getvalue()) < 1 << 19, len(o.getvalue())

# A machine asleep is waited for while the load runs, not counted against the cluster, and given up after it.
def unseen(f, *a):
    try:
        f(*a)
    except hc.Unseen as e:
        return str(e)
r = run()
for m in r.ms:
    m.offsets, m.heard = {"w-hist": 0}, time.monotonic()
r.status, r.phase, m3 = lambda *_: (1, "node 13 down"), "running", r.ms[2]
hc.HEAL, hc.AWAY, hc.SILENT, m3.heard = 0.05, 0.6, 0.2, time.monotonic() - 9
hc.time = types.SimpleNamespace(**{**vars(time), "sleep": lambda s: time.sleep(min(s, 0.01))})
hc.Machine.ask, ask = lambda self, do, wait=60, **a: (_ for _ in ()).throw(hc.Down(self.name)) if self is m3 else {"procs": {"w-hist": 0}, "rc": 0, "out": ""}, hc.Machine.ask
threading.Timer(0.5, lambda: setattr(r, "phase", "stopping the load")).start()
began = time.monotonic()
assert "m3 has said nothing" in unseen(r.healthy, "the cluster after kill-ctl on m1") and time.monotonic() - began > 0.4
assert "m3 has said nothing" in unseen(r.finish)
r.ms[0].sure = lambda *a, **k: {"rc": 124, "out": "no end"}
assert "m3 has said nothing" in unseen(r.ms[0].sh, "read everything"), "a read that hung for a sleeper's copy is a finding"
del r.ms[0].sure
for m in r.ms:
    m.heard = time.monotonic() + 60  # m3 answers its pings, but not this
try:
    m3.sure("look", 0.1)
    raise SystemExit("a request without an answer was given one")
except hc.Failed as e:
    assert "answers, but not to: look" in str(e), e
hc.Machine.ask = ask

# A history that does not come ends the checks, by name.
r.ms[1].fetch = lambda *a: "exit 255"
r.ms[0].fetch = lambda *a: ""
assert unseen(r.collect) == "w-hist.hist of m2: exit 255"
hc.time = time

# A link cut inside an answer is made again.
m = r.ms[0]
os.makedirs(m.dir)
with open(f"{m.dir}/{hc.AGENT}", "w") as f:
    f.write(f"""import os, sys
if not os.path.exists({m.dir!r} + "/cut"):
    open({m.dir!r} + "/cut", "w").close()
    sys.stdout.write('{{"id": 1, "out": "half of')
    sys.exit()
for l in sys.stdin:
    print('{{"id": 1, "raw": 1}}', flush=True)
""")
m.connect()
time.sleep(3)
assert m.ask("ping", 5)["raw"] == 1
r.over = True
m.link.kill()

# An agent that ended before its socket was there says why.
os.makedirs(f"{m.dir}/logs")
open(f"{m.dir}/logs/agent.log", "w").write("boom")
try:
    raise SystemExit(f"an agent that never was is {r.agent_up(m)}")
except hc.Failed as e:
    assert "boom" in str(e), e

# The end stops what bears the run's unit, a start that waits for room too, and nothing else; its logs come first.
def lives(*argv):
    return subprocess.Popen([sys.executable, "-c", "import time; time.sleep(60)", *argv])
json.dump({"dir": m.dir, "unit": "rs-home-t0-m1.scope"}, open(f"{m.dir}/agent.json", "w"))
ours, other, stranger = lives("--unit=rs-home-t0-m1", "-p"), lives("--unit=rs-home-t0-m12", "-p"), lives()
try:
    # After a reboot the number a tunnel left is anyone's.
    open(f"{m.dir}/tunnel.pid", "w").write(f"{stranger.pid} an-older-boot 77\n")
    r.over, m.ssh, popen = False, ["true"], subprocess.Popen
    def tunnel(argv, **kw):
        r.over = r.over or argv[0] == "true"
        return popen(argv, **kw)
    hc.subprocess.Popen = tunnel
    m.hold_tunnel()
    hc.subprocess.Popen = popen
    r.phase, m.placed = "running", True
    r.state()
    r.held.close()  # the controller is gone
    with contextlib.redirect_stdout(io.StringIO()) as o:
        hc.status(None)
    assert "ALARM: the controller stopped" in o.getvalue(), o.getvalue()
    m.fetch, fetch = lambda s, path, t=0: "exit 255" if path.endswith(".tgz") else hc.Machine.fetch(m, s, path), hc.Machine.fetch
    hc.Machine.fetch = lambda self, s, path, t=0: "exit 255" if path.endswith("m1.tgz") else fetch(self, s, path)
    args = types.SimpleNamespace(wipe=False)
    with contextlib.redirect_stdout(io.StringIO()) as o:
        assert hc.down(args) == 1 and os.path.exists(m.dir) and ours.poll() is None, "logs that did not come were removed"
        hc.Machine.fetch = fetch
        assert hc.down(args) == 0, o.getvalue()
    assert not os.path.exists(m.dir) and open(f"{r.dir}/m1/logs/agent.log").read() == "boom", o.getvalue()
    ours.wait(5)
    assert other.poll() is None and stranger.poll() is None
finally:
    [p.kill() for p in (ours, other, stranger)]

# Whatever ends a run, it is taken down and has a verdict; nothing that ends after that is a finding.
r, did = run(), []
r.check, r.plan, r.up = lambda: True, lambda: [], lambda: [][0]
r.evidence, r.down = lambda: (did.append("evidence"), [][0]), lambda: did.append("down")
assert r.go() == 1 and did == ["evidence", "down"] and "IndexError" in r.problem
r.problem = None
r.fail("late")
assert not r.problem
for how, p in left.items():
    storage = int(p.stdout.readline())
    try:
        assert p.wait(30) in (0, 1), how
        assert ends[how] in open(f"{work}/{how}/ended").read(), how
        time.sleep(0.2)
        with contextlib.suppress(ProcessLookupError):
            os.kill(storage, 0)
            raise SystemExit(f"{how}: the agent ended and left its storage daemon")
    finally:
        p.kill()
        with contextlib.suppress(ProcessLookupError):
            os.killpg(storage, signal.SIGKILL)

print("home-cluster-test: ok")
PY
tail -n 1 "$work/out" # the verdicts it makes up look like failures
