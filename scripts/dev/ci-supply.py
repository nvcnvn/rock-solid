#!/usr/bin/env python3
"""ci-supply.py [--advice|--hosted N [queue]]: runner supply and job demand for rock-solid's CI, plus the box's heavy lock and the Mac's
ledger, boxrun's queue times, then ADVICE lines for work that could be placed better. --advice prints only the ADVICE lines
(for polling); --hosted N says whether N try jobs may go to hosted now, and prints only "yes|sweep|no free queued sweep tries cap gates":
sweep is yes once the seed sweep is cancelled; then hosted slots free, hosted jobs queued, hosted jobs the sweep holds, try jobs
queued or running on hosted, the cap on those, and gate runs with a hosted job queued, while which it says no. The cap is TRY_BUSY while a
gate's jobs wait or are to come (its plan, or lane.py's lint before its push, is under way), else TRY_IDLE; with queue, N jobs within TRY_BUSY may go though no slot is
free, to wait at GitHub. It counts from poll.py's file, as everything here does, less the slots given out since (runs/hosted-claims.json),
under a lock: every waiting boxrun and tryrun asks it, twenty at one moment. While that file is old it prints only why.
Read-only: it never cancels, reruns or kills anything; an ADVICE line says what the coordinator could do."""
import calendar, json, os, re, subprocess, sys, time
from collections import Counter

import poll

ENV = dict(l.split("=", 1) for l in subprocess.run([os.path.join(os.path.dirname(os.path.abspath(__file__)), "env.sh")],
                                                   capture_output=True, text=True, check=True).stdout.splitlines())
KEY = ["-i", ENV["key"], "-o", "IdentitiesOnly=yes"] if ENV["key"] else []
# boxrun.sh's shared connection (sshcmd): sshd drops new ones at random once ten are being opened.
KEY += ["-o", "ControlMaster=auto", "-o", "ControlPersist=120", "-o", "ControlPath=~/.ssh/boxrun-%C"]
R = ENV["repo"]
ONLY = sys.argv[1:] == ["--advice"]
HOSTED = int(sys.argv[2]) if sys.argv[1:2] == ["--hosted"] else 0
# 15 and 30 of 40: a gate has about 21 hosted jobs, so one that comes to an idle account finds half of its runners free, and preempt.py makes it more.
TRY_BUSY, TRY_IDLE = poll.HOSTED_JOBS * 3 // 8, poll.HOSTED_JOBS * 3 // 4


def sh(args, timeout=60):
    try:
        p = subprocess.run(args, capture_output=True, text=True, timeout=timeout)
    except Exception:
        p = None
    return p.stdout if p else ""


def cls(labels):
    s = set(labels)
    for c in ("rs-mac", "sys2-gate", "sys2", "night"):
        if c in s:
            return c
    return "hosted" if any(l.startswith("ubuntu") for l in s) else "other"


def say(*a):
    if not ONLY:
        print(*a)


try:
    SNAP = poll.read(ENV)
except poll.Old as e:
    sys.exit(f"ci-supply: {e}")

online, busy, running, queued = Counter(), Counter(), Counter(), Counter()
for r in SNAP["runners"]:
    c = cls(l["name"] for l in r["labels"])
    online[c] += r["status"] == "online"
    busy[c] += bool(r["busy"])

runs = [{"databaseId": r["id"], "workflowName": os.path.basename(r["path"]).removesuffix(".yml"), "headBranch": r["head_branch"],
         "displayTitle": r["display_title"], "status": r["status"], "createdAt": r["created_at"], "startedAt": r["run_started_at"]}
        for r in SNAP["runs"] if r["status"] != "completed"]
lines, gate_q, hogs, stale, sweep_hosted, try_hosted, mac_stuck = [], {}, [], [], 0, 0, {}
gates_wait = gates_come = 0
gates = [r for r in runs if r["workflowName"] == "gate"]
for g in gates:
    br = g["headBranch"]
    if br.startswith("gate/"):
        stem = br.rsplit("-", 1)[0]
        if any(o["headBranch"] != br and o["headBranch"].rsplit("-", 1)[0] == stem and o["databaseId"] > g["databaseId"] for o in gates):
            stale.append((g["databaseId"], br, "a newer gate run of the same item exists"))
    elif br not in SNAP["pulls"] and br != "main":
        stale.append((g["databaseId"], br, "its pull request is closed or merged"))
for run in runs:
    rid, wf, br = run["databaseId"], run["workflowName"], run["headBranch"]
    if wf in ("try", "models") and br == "main" and run["displayTitle"] != wf:
        br = run["displayTitle"].split()[1]
    rr, rq, mq = Counter(), Counter(), 0
    listed = SNAP["jobs"].get(str(rid), [])
    age = time.time() - calendar.timegm(time.strptime(run.get("startedAt") or run["createdAt"], "%Y-%m-%dT%H:%M:%SZ"))
    # Just dispatched: a boxrun's one job, or up to tryrun.sh's 3. GitHub also has try runs of 2026-12-07 queued for good with no job.
    if HOSTED and wf == "try" and not listed and age < 600:
        n = 1 if "-box-" in br else 3
        rq["hosted"] += n; queued["hosted"] += n
    for j in listed:
        if j["status"] == "completed":
            continue
        c = cls(j["labels"])
        if j["status"] == "queued":
            # These workflows' hosted jobs past their max-parallel wait on the run, not for a runner.
            rq[c] += 1; queued[c] += not (wf in ("models", "sqlite", "sweep", "sweep-night") and c == "hosted")
            if wf == "gate" and c == "rs-mac" and time.time() - calendar.timegm(time.strptime(j["created_at"], "%Y-%m-%dT%H:%M:%SZ")) > 600:
                mac_stuck[rid] = br
            mq += c == "hosted" and j["name"].startswith("models")
        else:
            rr[c] += 1; running[c] += 1
    desc = " ".join([f"{c} run {n}" for c, n in rr.items()] + [f"{c} queued {n}" for c, n in rq.items()]) or "waiting"
    lines.append(f"  {rid} {wf} {br} (since {run['createdAt'][11:16]}Z): {desc}")
    if wf == "gate" and mq:
        gate_q[rid] = (mq, br)
    # A gate run older than 2 hours is stuck on a runner that is gone, and holds nobody off.
    if (wf == "gate" or (wf in ("posix", "maelstrom", "getting-started") and br.startswith("gate/"))) \
            and age < 7200:
        gates_wait += rq["hosted"] > 0
        # While its wait job runs, up to an hour, its plan and model jobs are not about to come.
        going = {j["name"] for j in listed if j["status"] != "completed"}
        gates_come += not listed or (bool(going & {"changes", "plan"}) and "wait" not in going)
    sweep_hosted += rr["hosted"] if wf == "sweep" else 0
    try_hosted += rr["hosted"] + rq["hosted"] if wf == "try" else 0
    # Agents' try runs and deeprun's dispatched models runs (each on a try/ branch) are dev work, never hogs; a models run
    # with no try/ branch, scheduled or dispatched, is the nightly.
    if (wf.startswith("sweep") or (wf == "models" and not br.startswith("try/"))) and rr["hosted"]:
        what = "nightly deep models (a cancelled deep config reruns from the start next night)" if wf == "models" else wf
        hogs.append(f"{rid} {what} holds {rr['hosted']} hosted")

if HOSTED:
    import fcntl
    pushing = subprocess.run(["pgrep", "-f", r"lane\.py (ship|batch|batch-drop|plan --go)( |$)"], capture_output=True).returncode == 0
    claims = f"{ENV['state']}/runs/hosted-claims.json"
    with open(claims + ".lock", "w") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        # A run shows at GitHub some seconds after its slots are given out, so those of a pass's last 45 s may not be in it.
        given = [c for c in poll.load(claims, []) if c[0] > SNAP["at"] - 45]
        taken, swept = sum(c[1] for c in given), any(c[2] for c in given)
        free, tries = poll.HOSTED_JOBS - running["hosted"] - queued["hosted"] - taken + swept * sweep_hosted, try_hosted + taken
        sweep_hosted *= not swept
        cap = TRY_BUSY if gates_wait or gates_come or pushing else TRY_IDLE
        fits = not gates_wait and tries + HOSTED <= cap
        word = "yes" if fits and free >= HOSTED else "sweep" if fits and sweep_hosted and not queued["hosted"] else "no"
        if word == "no" and fits and sys.argv[3:] == ["queue"] and tries + HOSTED <= TRY_BUSY:
            word = "sweep" if sweep_hosted else "yes"
        if word != "no":
            poll.save(claims, given + [[time.time(), HOSTED, word == "sweep"]])
    print(word, free, queued["hosted"], sweep_hosted, tries, cap, gates_wait)
    sys.exit(0)

say("class      online busy | running queued")
for c in ("hosted", "rs-mac", "sys2", "sys2-gate", "night"):
    on = poll.HOSTED_JOBS if c == "hosted" else online[c]
    say(f"{c:<10} {on:>6} {busy[c]:>4} | {running[c]:>7} {queued[c]:>6}")
hour = [f"{n} at {h[-2:]}h ({same} more unchanged, not counted)" for h, (n, same) in list(SNAP["hours"].items())[-2:]]
say(f"GitHub requests of the poller: {', '.join(hour)}; {SNAP['left']} left of the account's until {time.strftime('%H:%M', time.localtime(SNAP['reset']))}")
say("")
for l in lines:
    say(l)

advice = []
# Idle by the gate plan's own rules (the Mac's ledger, conform on sys2, the box's load), as tryrun.sh asks: an online
# runner the plan would refuse is no reason to re-plan.
free = sh(["env", f"MAC_RUNNERS={SNAP['mac_runners']}", f"GH_SNAPSHOT={ENV['state']}/runs/github.json",
           f"SYS2_ONLINE={'yes' if online['sys2'] else ''}", f"GH_REPO={R}",
           ENV["main"] + "/scripts/gate-plan.sh", "--self-hosted"]).split()
idle = " ".join(f"{c}:{n}" for c, n in zip(free[::2], free[1::2]) if n != "0")
for rid, (n, br) in gate_q.items():
    if idle and n >= 5:
        advice.append(f"ADVICE: gate run {rid} ({br}) has {n} model jobs queued for hosted while self-hosted idle: {idle}. "
                      f"Re-plan: scripts/dev/cancel.sh {rid} 're-plan', then gh run rerun {rid} (passes stay cached; test and seeds rerun). Ask the user first.")
if len(gate_q) >= 2:
    advice.append(f"ADVICE: {len(gate_q)} gate runs have model jobs queued at once ({', '.join(b for _, b in gate_q.values())}). "
                  "A stacked one re-checks its base's uncached configs: rerun it after the base's models finish.")
for c in ("rs-mac", "sys2", "sys2-gate", "night"):
    if queued[c] and not online[c]:
        advice.append(f"ADVICE: {queued[c]} jobs queued on {c} with no online runner; they wait until GitHub drops them at 24 h.")
for rid, br in mac_stuck.items():
    if not online["rs-mac"]:
        advice.append(f"ADVICE: gate run {rid} ({br}) has a job queued 10+ min for rs-mac, which is offline: scripts/dev/cancel.sh {rid} 'rs-mac offline', then "
                      f"gh run rerun {rid} once it shows cancelled. A full rerun plans again in its changes job, on hosted once the "
                      "Mac's heartbeat is 10 min stale; gh run rerun --failed would keep the Mac matrix.")
for rid, br, why in stale:
    advice.append(f"ADVICE: gate run {rid} ({br}) is superseded: {why}. It holds runners for nothing: scripts/dev/cancel.sh {rid} 'superseded'.")
if gate_q:
    advice += [f"ADVICE: {h} while a gate queues hosted jobs (dev work first)." for h in hogs]

box = "" if not ENV["box"] else sh(["ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=5", *KEY, ENV["box"], r'''
held=free; flock -n ~/.cache/rock-solid/heavy.lock true || held=held
echo "lock $held, load $(cut -d' ' -f1-3 /proc/loadavg)"
~/runs/res ls | sed -nE 's/^  (running|backfill) .* ([0-9]+)m  pid [0-9]+  (.*)/  \2 min \3/p' | cut -c1-120'''], timeout=20).strip()
say("")
say("box: " + (box or "unreachable"))
if box.startswith("lock held"):
    for l in box.splitlines()[1:]:
        if int(l.split()[0]) >= 90:
            advice.append(f"ADVICE: box lock held; a run there for 90+ min: {l.strip()} — check it is dev work, not a deep/heavy run blocking agents.")
            break
stuck = []
mac = sh([__import__("os").path.expanduser("~/.claude/bin/res"), "ls"]).splitlines()
if mac:
    # boxrun.sh asks every machine in turn and leaves an entry at each, so only a request made on the Mac itself is stuck there.
    waits = [re.match(r"\s*waiting\s+(\d+) cpu\s+(\d+) GB\s+(\d+)m\s+pid \d+\s+(.*)", l) for l in mac]
    waits = [(int(w[1]), int(w[2]), int(w[3]), w[4]) for w in waits if w]
    stuck = [w for w in waits if "boxrun" not in w[3] and w[2] >= 5]
    say(f"mac: {mac[0]}; waiting {len(waits)}, of them {sum('boxrun' in w[3] for w in waits)} boxruns that try other machines too")

# boxrun.sh's runners, each with its own ledger (~/runs/res) of the runs it admitted.
HOME = os.path.expanduser("~")
room = []
with open(os.path.join(os.path.dirname(os.path.abspath(__file__)), "boxrun.sh")) as f:
    CAPS = {n: (int(c), int(g)) for n, c, g in re.findall(r"([\w-]+)\) echo (\d+) (\d+) ;;", f.read())}
for name, ssh in (("box", KEY + [ENV["box"]]),
                  ("lap", KEY + [ENV["lap"]]),
                  ("lap2", ["-4"] + KEY + [ENV["lap2"]]),
                  ("rs-test", ["-F", f"{HOME}/.lima/rs-test/ssh.config", "lima-rs-test"])):
    if ONLY and not stuck:
        break
    if not ssh[-1]:
        say(f"runner {name}: no line in dev-hosts (scripts/dev/README.md)")
        continue
    out = sh(["ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=5"] + ssh +
             ["[ -x ~/runs/res ] && ~/runs/res ls | awk 'NR > 1 { n++; c += $2; m += $4 } END { print n + 0, c + 0, m + 0 }'"],
             timeout=20).split()
    cpu, gb = [c - int(b) for c, b in zip(CAPS.get(name, ()), out[1:])] or (0, 0)
    say(f"runner {name}: " + (f"boxrun runs {out[0]}, {out[1]} cpu {out[2]} GB booked, {cpu} cpu {gb} GB free" if len(out) == 3 else "unreachable or no ledger"))
    if any(w[0] <= cpu and w[1] <= gb for w in stuck):
        room.append(f"{name} ({cpu} cpu {gb} GB)")
if room:
    advice.append(f"ADVICE: {len(stuck)} requests wait 5+ min for the Mac ({'; '.join(w[3][:50] for w in stuck[:4])}) while there is room on {', '.join(room)}: "
                  "a package, seed or TLC run among them goes through scripts/dev/boxrun.sh; lint and pregate stay.")

# Queue time: from boxrun.sh's call to its run's start on a runner or a hosted job.
q = ENV["state"] + "/runs/run-queue.tsv"
try:
    with open(q) as f:
        rows = [l.rstrip("\n").split("\t") for l in f][1:]
    day = [r for r in rows if float(r[1]) > time.time() - 86400]
except (OSError, ValueError, IndexError):
    day = []
if day:
    w = sorted(int(r[2]) for r in day)
    by = Counter(r[3] for r in day)
    say(f"boxrun queue, last 24 h: {len(w)} runs, p50 {w[len(w) // 2]} s, p90 {w[min(len(w) - 1, len(w) * 9 // 10)]} s, "
        f"max {w[-1]} s; " + " ".join(f"{k} {n}" for k, n in by.most_common()))

log = ENV["state"] + "/runs/ci-util.tsv"
with open(log, "a") as f:
    if not f.tell():
        f.write("time\thosted_run\thosted_q\tmac_on\tmac_busy\tsys2_on\tsys2_busy\tgates\tbox\tadvice\n")
    f.write("\t".join(map(str, [time.strftime("%Y-%m-%dT%H:%M%z"), running["hosted"], queued["hosted"], online["rs-mac"], busy["rs-mac"],
        online["sys2"], busy["sys2"], sum(1 for r in runs if r["workflowName"] == "gate" and r["status"] != "completed"),
        "held" if box.startswith("lock held") else ("free" if box else "?"), len(advice)])) + "\n")
say(subprocess.run([os.path.join(os.path.dirname(os.path.abspath(__file__)), "loops.sh")], capture_output=True, text=True).stdout.strip())
if not ONLY:
    print()
for a in advice:
    print(a)
if not ONLY and not advice:
    print("no advice: nothing to place better")
