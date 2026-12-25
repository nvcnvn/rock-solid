#!/usr/bin/env python3
"""ci-supply.py [--advice|--advice-keys|--hosted N [queue] [mine=TICKET] [TICKET...]]: runner supply and job demand for rock-solid's CI, plus the box's heavy lock and the Mac's
ledger, boxrun's queue times, then ADVICE lines for work that could be placed better. --advice prints only the ADVICE lines
(for polling), --advice-keys the same as "key<TAB>text" for the watchdog (opscheck.py); --hosted N says whether N try jobs may go to hosted now, and prints only "yes|sweep|behind|no free queued sweep tries cap gates":
sweep is yes once the seed sweep is cancelled; then hosted slots free, hosted jobs queued, hosted jobs the sweep holds, try jobs
queued or running on hosted, the cap on those, and gate runs with a hosted job queued, while which it says no. The cap is TRY_BUSY while a
gate's jobs wait or are to come (its second stage is not planned yet, or lane.py's lint before its push is under way), else TRY_IDLE; with queue, N jobs within TRY_BUSY may go though no slot is
free, to wait at GitHub. The TICKETs are the older tryruns in line (ghrun.sh's ghrun_line), oldest first: each that could go now is left its slots, "behind" being the
answer when those are what is missing; one that could not, as its jobs do not all fit, is passed until it asked PATIENCE seconds ago, and by nobody after. Its own TICKET leaves the line with
the slots it is given. It counts from poll.py's file, as everything here does, less the slots given out since (runs/hosted-claims.json),
under a lock: every waiting boxrun and tryrun asks it, twenty at one moment. While that file is old it prints only why.
On a cloud machine it counts what GitHub shows that session, which is no runner but hosted; N jobs may go, if need be to wait at GitHub, while no gate waits, the caps above hold and
the machine's own runs (runs/own-runs.tsv) have at most CLOUD_JOBS with them; the sweep is never cancelled, and there is no ADVICE: that is the coordinator's.
Read-only: it never cancels, reruns or kills anything; an ADVICE line says what the coordinator could do."""
import calendar, json, os, re, subprocess, sys, time
from collections import Counter

import poll
from machines import free, machines, runners

ENV = dict(l.split("=", 1) for l in subprocess.run([os.path.join(os.path.dirname(os.path.abspath(__file__)), "env.sh")],
                                                   capture_output=True, text=True, check=True).stdout.splitlines())
MACHINES, CLASSES = machines(ENV), tuple(runners(ENV))
R = ENV["repo"]
KEYS = sys.argv[1:] == ["--advice-keys"]
ONLY = KEYS or sys.argv[1:] == ["--advice"]
HOSTED = int(sys.argv[2]) if sys.argv[1:2] == ["--hosted"] else 0
# From then on the slots that end are kept for the oldest until its jobs fit: at the most an hour more, a try job's limit, beside what gates, older runs and cloud sessions take.
PATIENCE = 600
# 15 and 30 of 40: a gate has about 21 hosted jobs, so one that comes to an idle account finds half of its runners free, and preempt.py makes it more.
CLOUD_JOBS = 3
TRY_BUSY, TRY_IDLE = poll.HOSTED_JOBS * 3 // 8, poll.HOSTED_JOBS * 3 // 4


def sh(args, timeout=60):
    try:
        p = subprocess.run(args, capture_output=True, text=True, timeout=timeout)
    except Exception:
        p = None
    return p.stdout if p else ""


def cls(labels):
    s = set(labels)
    for c in CLASSES:
        if c in s:
            return c
    if ENV["cloud"] and "self-hosted" in s and len(s) > 1:
        return min(s - {"self-hosted"})  # the list of machines there names none of the Mac's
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
        # Its second stage comes once its first job ended, and that stage's models once its plan did; while its wait job runs, up
        # to an hour, the plan is not about to.
        done = {j["name"] for j in listed if j["status"] == "completed"}
        waits = any(j["name"] == "wait" and j["status"] != "completed" for j in listed)
        gates_come += not listed or (wf == "gate" and ("first" not in done or ("plan" not in done and not waits)))
    sweep_hosted += rr["hosted"] if wf == "sweep" else 0
    try_hosted += rr["hosted"] + rq["hosted"] if wf == "try" else 0
    # Agents' try runs and deeprun's dispatched models runs (each on a try/ branch) are dev work, never hogs; a models run
    # with no try/ branch, scheduled or dispatched, is the nightly.
    if (wf.startswith("sweep") or (wf == "models" and not br.startswith("try/"))) and rr["hosted"]:
        what = "nightly deep models (a cancelled deep config reruns from the start next night)" if wf == "models" else wf
        hogs.append(f"{rid} {what} holds {rr['hosted']} hosted")

own_hosted = 0
if ENV["cloud"]:
    try:
        with open(f"{ENV['state']}/runs/own-runs.tsv") as f:
            own = {r[0]: int(r[3]) for r in (l.rstrip("\n").split("\t") for l in f)}
    except OSError:
        own = {}
    for run in runs:
        rid = str(run["databaseId"])
        if rid in own:
            listed = [j for j in SNAP["jobs"].get(rid, []) if j["status"] != "completed"]
            own_hosted += sum(cls(j["labels"]) == "hosted" for j in listed) if SNAP["jobs"].get(rid) else own[rid]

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

        def answer(n, ahead, queue):
            """answer says whether n jobs may go when ahead slots are left to others."""
            room, jobs = free - ahead, tries + ahead + n
            if gates_wait or jobs > cap:
                return "no"
            if ENV["cloud"]:
                # With no slot free its few jobs queue at GitHub, a boxrun's too: agents' runs and the nightlies leave none free for hours. The
                # sweep's slots are not a cloud session's to take: the Mac's preempt.py takes them for a try job that stays queued.
                return "yes" if own_hosted + taken + ahead + n <= CLOUD_JOBS and (room >= n or jobs <= TRY_BUSY) else "no"
            if room >= n:
                return "yes"
            if sweep_hosted and (not ahead or room + sweep_hosted >= n) and (not queued["hosted"] or queue and jobs <= TRY_BUSY):
                return "sweep"
            return "yes" if queue and jobs <= TRY_BUSY else "no"

        queue, line = "queue" in sys.argv[3:], f"{ENV['state']}/runs/try-line/"
        mine = [a[5:] for a in sys.argv[3:] if a.startswith("mine=")]
        ahead = 0
        for ticket in sys.argv[3:]:
            if ticket == "queue" or ticket.startswith("mine="):
                continue
            try:
                with open(line + ticket) as f:
                    n = int(f.read().split()[0])
            except (OSError, ValueError, IndexError):
                continue  # it went since the caller looked
            if answer(n, ahead, True) != "no":
                ahead += n
            elif time.time() - int(ticket.split("-")[0]) > PATIENCE:
                ahead = float("inf")
                break
        word = answer(HOSTED, ahead, queue)
        if word == "no" and ahead and answer(HOSTED, 0, queue) != "no":
            word = "behind"
        if ENV["cloud"]:
            sweep_hosted = 0
            if own_hosted + taken + HOSTED > CLOUD_JOBS:
                tries, cap = own_hosted + taken, CLOUD_JOBS
        if word in ("yes", "sweep"):
            poll.save(claims, given + [[time.time(), HOSTED, word == "sweep"]])
            for ticket in mine:
                if os.path.exists(line + ticket):
                    os.remove(line + ticket)
    # In one write, as twenty answers go to one file in the tests: print makes one a word under PYTHONUNBUFFERED.
    sys.stdout.write(" ".join(map(str, (word, free, queued["hosted"], sweep_hosted, tries, cap, gates_wait))) + "\n")
    sys.exit(0)

say("class      online busy | running queued")
for c in ("hosted", *(CLASSES or sorted((set(running) | set(queued)) - {"hosted"}))):
    on = poll.HOSTED_JOBS if c == "hosted" else "?" if ENV["cloud"] else online[c]
    say(f"{c:<10} {on:>6} {busy[c]:>4} | {running[c]:>7} {queued[c]:>6}")
hour = [f"{n} at {h[-2:]}h ({same} more unchanged, not counted)" for h, (n, same) in list(SNAP["hours"].items())[-2:]]
say(f"GitHub requests of the poller: {', '.join(hour)}; {SNAP['left']} left of the account's until {time.strftime('%H:%M', time.localtime(SNAP['reset']))}")
say("")
for l in lines:
    say(l)

def queue_times():
    """queue_times says how long boxrun's runs waited: from its call to its run's start on a runner or a hosted job."""
    try:
        with open(ENV["state"] + "/runs/run-queue.tsv") as f:
            rows = [l.rstrip("\n").split("\t") for l in f][1:]
        day = [r for r in rows if float(r[1]) > time.time() - 86400]
    except (OSError, ValueError, IndexError):
        day = []
    if day:
        w = sorted(int(r[2]) for r in day)
        by = Counter(r[3] for r in day)
        say(f"boxrun queue, last 24 h: {len(w)} runs, p50 {w[len(w) // 2]} s, p90 {w[min(len(w) - 1, len(w) * 9 // 10)]} s, "
            f"max {w[-1]} s; " + " ".join(f"{k} {n}" for k, n in by.most_common()))


if ENV["cloud"]:
    say(f"\nthis machine: {own_hosted} of its {CLOUD_JOBS} hosted jobs queued or running; its ledger:")
    say(sh([os.path.expanduser("~/.claude/bin/res"), "ls"]).rstrip())
    queue_times()
    sys.exit(0)

advice = []


def advise(key, text):
    """advise adds a line; its key stays the same while the cause does, though the counts in the text change."""
    advice.append((key, text))


def ask(m, command):
    """ask returns what the machine answers, "" for none; a VM is asked too, as boxrun.sh asks it."""
    return sh(m.ssh[:1] + ["-o", "ConnectTimeout=5"] + m.ssh[1:] + [command], timeout=20) if m.ssh else ""


box = "" if "box" not in MACHINES else ask(MACHINES["box"], r'''
held=free; flock -n ~/.cache/rock-solid/heavy.lock true || held=held
echo "lock $held, load $(cut -d' ' -f1-3 /proc/loadavg)"
~/runs/res ls | sed -nE 's/^  (running|backfill) .* ([0-9]+)m  pid [0-9]+  (.*)/  \2 min \3/p' | cut -c1-120''').strip()
# Idle by the gate plan's own rules, as tryrun.sh asks: an online runner the plan would refuse is no reason to re-plan. The plan runs on the
# box and reads its load there, so it is asked for here, a silent box counting as a busy one. The Mac's free cpu is the less of what its
# heartbeat told GitHub, which the plan goes by, and what its ledger has now, which a job would wait for.
load = re.search(r"load ([\d.]+)", box)
mac_runners, now = SNAP["mac_runners"], sh([ENV["main"] + "/scripts/mac-runners.sh", "free"]).split()
if now and "@" in mac_runners:
    beat, _, told = mac_runners.partition(":")
    mac_runners = f"{beat}:{min(int(told or now[0]), int(now[0]))}"
unused = sh(["env", f"MAC_RUNNERS={mac_runners}", f"GH_SNAPSHOT={ENV['state']}/runs/github.json", f"SYS2_LOAD={load[1] if load else 99}",
           f"SYS2_ONLINE={'yes' if online['sys2'] else ''}", f"GH_REPO={R}",
           ENV["main"] + "/scripts/gate-plan.sh", "--self-hosted"]).split()
idle = " ".join(f"{c}:{n}" for c, n in zip(unused[::2], unused[1::2]) if n != "0")
for rid, (n, br) in gate_q.items():
    if idle and n >= 5:
        advise(f"replan {rid}", f"gate run {rid} ({br}) has {n} model jobs queued for hosted while self-hosted idle: {idle}. "
                      f"Re-plan: scripts/dev/cancel.sh {rid} 're-plan', then gh run rerun {rid} (passes stay cached; test and seeds rerun). Ask the user first.")
if len(gate_q) >= 2:
    advise("models queued twice", f"{len(gate_q)} gate runs have model jobs queued at once ({', '.join(b for _, b in gate_q.values())}). "
                  "A stacked one re-checks its base's uncached configs: rerun it after the base's models finish.")
for c in CLASSES:
    if queued[c] and not online[c]:
        advise(f"{c} offline", f"{queued[c]} jobs queued on {c} with no online runner; they wait until GitHub drops them at 24 h.")
for rid, br in mac_stuck.items():
    if not online["rs-mac"]:
        advise(f"rs-mac {rid}", f"gate run {rid} ({br}) has a job queued 10+ min for rs-mac, which is offline: scripts/dev/cancel.sh {rid} 'rs-mac offline', then "
                      f"gh run rerun {rid} once it shows cancelled. A full rerun plans again in its changes job, on hosted once the "
                      "Mac's heartbeat is 10 min stale; gh run rerun --failed would keep the Mac matrix.")
for rid, br, why in stale:
    advise(f"superseded {rid}", f"gate run {rid} ({br}) is superseded: {why}. It holds runners for nothing: scripts/dev/cancel.sh {rid} 'superseded'.")
if gate_q:
    for h in hogs:
        advise(f"hosted {h.split()[0]}", f"{h} while a gate queues hosted jobs (dev work first).")

say("")
say("box: " + (box or "unreachable"))
if box.startswith("lock held"):
    for l in box.splitlines()[1:]:
        if int(l.split()[0]) >= 90:
            advise("box lock", f"box lock held; a run there for 90+ min: {l.strip()} — check it is dev work, not a deep/heavy run blocking agents.")
            break
stuck = []
mac = sh([os.path.expanduser("~/.claude/bin/res"), "ls"]).splitlines()
if mac:
    # boxrun.sh asks every machine in turn and leaves an entry at each, so only a request made on the Mac itself is stuck there.
    waits = [re.match(r"\s*waiting\s+(\d+) cpu\s+(\d+) GB\s+(\d+)m\s+pid \d+\s+(.*)", l) for l in mac]
    waits = [(int(w[1]), int(w[2]), int(w[3]), w[4]) for w in waits if w]
    stuck = [w for w in waits if "boxrun" not in w[3] and w[2] >= 5]
    say(f"mac: {mac[0]}; waiting {len(waits)}, of them {sum('boxrun' in w[3] for w in waits)} boxruns that try other machines too")

# boxrun.sh's runners, each with its own ledger (~/runs/res) of the runs it admitted.
room = []
for name, m in MACHINES.items():
    # rs-ci's are entries of the Mac's ledger above, and it starts only for work.
    if m.reach == "self" or name == "rs-ci":
        continue
    if ONLY and not stuck:
        break
    if not m.ssh:
        say(f"runner {name}: no line in dev-hosts (scripts/dev/README.md)")
        continue
    cpu, gb, text = free(m)
    say(f"runner {name}: {text}")
    if any(w[0] <= cpu and w[1] <= gb for w in stuck):
        room.append(f"{name} ({cpu} cpu {gb} GB)")
if room:
    advise("the Mac is full", f"{len(stuck)} requests wait 5+ min for the Mac ({'; '.join(w[3][:50] for w in stuck[:4])}) while there is room on {', '.join(room)}: "
                  "a package, seed or TLC run among them goes through scripts/dev/boxrun.sh; lint and pregate stay.")

queue_times()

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
for key, a in advice:
    print(f"{key}\t{a}" if KEYS else f"ADVICE: {a}")
if not ONLY and not advice:
    print("no advice: nothing to place better")
