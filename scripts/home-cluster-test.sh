#!/bin/bash
# home-cluster-test.sh: scripts/home-cluster.py's own test, without a cluster: the faults' schedule, which
# errors a fault excuses, what the acknowledged files owe, the verdict, and an agent over its link.
set -euo pipefail
cd "$(dirname "$0")"
work=$(mktemp -d /tmp/rs-hct.XXXXXX) # short: a Unix socket's path holds about 100 bytes
trap 'rm -rf "$work"' EXIT
RS_HOME_BASE=$work/base PYTHONDONTWRITEBYTECODE=1 python3 - "$work" <<'PY'
import importlib.util, json, os, shutil, signal, subprocess, sys, time, types
spec = importlib.util.spec_from_file_location("hc", "home-cluster.py")
hc = importlib.util.module_from_spec(spec)
spec.loader.exec_module(hc)
work = sys.argv[1]
os.makedirs(hc.BASE)

def run(suite="night", **kw):
    a = dict(suite=suite, hosts="local local local", minutes=480, seed=7, faults="", every=(10, 20), wipe=False)
    shutil.rmtree(hc.BASE)  # a run is named by its second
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

# A removal frees its directory's files, and a line cut short acknowledges nothing.
with open(f"{work}/acked", "w") as f:
    f.write("+ a-1/0 aa\n+ a-10/0 bb\n- a-1\n+ a-2/0 c")
assert hc.owed([f"{work}/acked"]) == {"a-10/0": "bb"}

# The verdict: a machine long away or a load that did nothing is no pass.
def verdict(**kw):
    r = run()
    r.faults, r.hist = [], {"ops": 900, "per_host": {"m1": 500, "m3": 400}, "reads": 1, "cross_reads": 1, "closes": 1, "unended": 0, "widened_ms": 1, "break": "", "stalls": []}
    for m in (r.ms[0], r.ms[2]):
        m.offsets = {"w-hist": 0, "w-git": 0}
        r.oks[f"git on {m.name}"] = 3
    for k, v in kw.items():
        v(r)
    return r.verdict()
assert verdict() == 0
assert verdict(away=lambda r: setattr(r.ms[1], "gone", 700)) == 3
assert verdict(idle=lambda r: r.oks.pop("git on m3")) == 3
assert verdict(few=lambda r: r.hist["per_host"].update(m3=2)) == 3
assert verdict(bad=lambda r: r.fail("x")) == 1

# An agent over its link: a process started, killed, started again, its log read, and nothing left.
r = run("up")
m = r.ms[0]
os.makedirs(f"{m.dir}/logs")
shutil.copy("home-cluster.py", m.dir)
json.dump({"dir": m.dir, "unit": "none", "max_seconds": 60}, open(f"{m.dir}/agent.json", "w"))
agent = subprocess.Popen([sys.executable, f"{m.dir}/home-cluster.py", "agent", f"{m.dir}/agent.json"])
try:
    r.wait_for(lambda: os.path.exists(f"{m.dir}/agent.sock"), 20, "agent", 0.05)
    m.connect()
    r.wait_for(lambda: m.link, 10, "link", 0.05)
    p = m.sure("ping")
    assert p["sent"] <= p["raw"] <= p["at"], p
    m.sure("start", name="w-x", argv=["sh", "-c", "echo ok 1; echo cut; printf half; exec sleep 60"])
    time.sleep(0.5)
    look = m.sure("look", offsets={"w-x": 0})
    assert look["procs"] == {"w-x": None} and look["logs"]["w-x"]["text"] == "ok 1\ncut\n", look
    m.sure("signal", sig=signal.SIGKILL, names=["w-x"])
    time.sleep(0.3)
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
    m.sure("quit", wipe=True)
    r.over = True
    assert agent.wait(10) == 0 and os.listdir(m.dir) == [], os.listdir(m.dir)
finally:
    agent.kill()

import contextlib, io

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

# A controller that is gone leaves no pass behind it.
r.state("running")
s = json.load(open(f"{r.dir}/state.json"))
s["pid"], s["at"] = 1, time.time() - 900
json.dump(s, open(f"{r.dir}/state.json", "w"))
os.rename(r.dir, f"{hc.BASE}/run.99999999-000000")
with contextlib.redirect_stdout(io.StringIO()) as o:
    hc.status()
assert "ALARM: the controller stopped" in o.getvalue(), o.getvalue()
print("home-cluster-test: ok")
PY
