#!/usr/bin/env python3
"""opscheck.py: the daily tools and machines, checked by themselves. The watchdog (lane.py watch) runs its six cases every 10 minutes:
  advice    a line of ci-supply.py --advice that has stood for 30 minutes
  machine   a machine of dev-hosts that has not answered for a day, that refuses our logins on two passes, or that answers and got no boxrun
            for a day while runs that fit what boxrun.sh finds free there waited over 10 minutes; and one that dev-hosts or GitHub's
            runners name otherwise than the list (the file machines) does
  due       no workflow check for 3 days, or for one when the machines, the runners or a workflow changed since: workflow-check.md is its brief
  red       a workflow's run on main, on a schedule or for a release's tag failed, until one passes; those that tell it elsewhere are RED_ELSEWHERE
  retried   a job of a gate's run failed on an earlier attempt, and its rerun has not ended, perhaps not begun: GitHub shows the rerun alone
  unstarted a gate's run that GitHub left queued with no job for 30 minutes, until a newer one of its workflow passed, which land.sh then counts
lane.py listen waits for a finding by listen below, and the watchdog shows the user one that stood 30 minutes with nobody listening.
  opscheck.py checked REPORT    a check is done, its findings in REPORT: appends its line (time, setup, numbers of waits.py, REPORT) to
                                workflow-check.tsv in the state folder
What the cases remember is runs/opscheck.json there, each answer of a machine, and whether the VM rs-test is up, a line of runs/answers.tsv."""
import concurrent.futures, contextlib, datetime, glob, os, subprocess, sys, time

import poll
from machines import AWAY, NO_LEDGER, REFUSES, free, machines, runners

DEV = os.path.dirname(os.path.abspath(__file__))
DAY, STANDS, WAITED = 86400, 1800, 600
# Workflows whose red runs the watchdog leaves alone, and who tells of them.
RED_ELSEWHERE = {
    "seeds-main": "a test that fails there gets an issue naming the landings it covers",
    "sweep": "a seed that fails gets an issue with its replay",
    "sweep-night": "nobody: it was removed, and its last run stays red on GitHub's list",
}
PASS = 1500  # two passes of the watchdog at most this far apart are one after the other


def rows(path):
    """rows returns a table's lines as lists, without its header; none for no table."""
    with contextlib.suppress(OSError), open(path, errors="replace") as f:
        return [l.rstrip("\n").split("\t") for l in f][1:]
    return []


def cases(env, dry):
    """cases returns the watchdog's cases; they write what they remember unless dry."""
    state, now = env["state"], time.time()
    memory = f"{state}/runs/opscheck.json"
    kept = poll.load(memory, {})

    def keep():
        if not dry:
            poll.save(memory, kept)

    def advice(lanes, procs):
        p = subprocess.run([f"{DEV}/ci-supply.py", "--advice-keys"], capture_output=True, text=True, timeout=200)
        if p.returncode:
            raise OSError(p.stderr.strip()[-150:])
        said = dict(l.split("\t", 1) for l in p.stdout.splitlines() if "\t" in l)
        since = kept["advice"] = {k: kept.get("advice", {}).get(k, now) for k in said}
        keep()
        yield from ((k, f"ci-supply.py has said so for {(now - since[k]) / 60:.0f} min: {said[k]}") for k in said if now - since[k] >= STANDS)

    def machine(lanes, procs):
        listed = machines(env)
        with contextlib.suppress(OSError), open(env["hosts"]) as f:
            names = [l.split()[0] for l in f if l.strip() and not l.strip().startswith("#")]
            yield from ((n, "dev-hosts has it and scripts/dev/machines does not: no tool uses it; add its line")
                        for n in names if n not in ("key", "private", *listed))
        with contextlib.suppress(poll.Old):  # requests tells that
            want, have = runners(env), registered(env)
            yield from ((f"runners {c}", f"GitHub has {have.get(c, 0)} of them and scripts/dev/machines {want.get(c, 0)}: correct the list, or register them")
                        for c in {*want, *have} if want.get(c, 0) != have.get(c, 0))
        ours = [m for m in listed.values() if m.reach in ("lent", "server") and m.ssh]
        with concurrent.futures.ThreadPoolExecutor(8) as pool:
            answers = dict(zip([m.name for m in ours], pool.map(free, ours)))
        queue = [(float(r[1]), float(r[2]), r[3], float(r[4]), float(r[5])) for r in rows(f"{state}/runs/run-queue.tsv")
                 if len(r) > 5 and r[1].isdigit()]
        fresh = queue[kept.get("queue", len(queue)):]  # a run is written when it ends
        kept["queue"] = len(queue)
        for m in ours:
            s = kept.setdefault("machines", {}).setdefault(m.name, {"answered": now, "ran": now, "missed": 0})
            ran = max([s["ran"]] + [at for at, _, on, *_ in queue if on == m.name])
            if ran > s["ran"]:
                s.update(ran=ran, missed=0)
            cpu_free, gb_free, text = answers[m.name]
            s["refused"] = s.get("refused", 0) + 1 if text == REFUSES else 0
            if s["refused"] > 1:
                yield m.name, f"it {REFUSES}, {s['refused']} passes in a row: ssh -v to it, and its sshd's log (journalctl -u ssh)"
            elif text == NO_LEDGER:
                yield m.name, f"it answers and {NO_LEDGER}, so boxrun.sh cannot use it"
            elif text not in (AWAY, REFUSES):
                if now - s["answered"] < PASS:
                    s["missed"] += sum(waited >= WAITED and on != m.name and cpu <= cpu_free and gb <= gb_free for _, waited, on, cpu, gb in fresh)
                s["answered"] = now
                if now - ran > DAY and s["missed"]:
                    yield m.name, f"it answers and got no boxrun for {(now - ran) / DAY:.0f} d, while {s['missed']} runs that fit it waited 10+ min: " \
                                  f"BOXRUN_RUNNER={m.name} BOXRUN_DRY=1 scripts/dev/boxrun.sh true"
            elif text == AWAY and now - s["answered"] > DAY:
                yield m.name, f"it has not answered for {(now - s['answered']) / DAY:.0f} d: wake it, or take its line out of dev-hosts"
        keep()
        up = {n: a[2] not in (AWAY, REFUSES) for n, a in answers.items()}
        if "rs-test" in listed:  # waits.py counts its idle time only while it is up
            with contextlib.suppress(OSError, subprocess.TimeoutExpired):
                up["rs-test"] = subprocess.run(["limactl", "list", "--format", "{{.Status}}", "rs-test"], capture_output=True, text=True, timeout=30).stdout.strip() == "Running"
        if not dry and up:
            with open(f"{state}/runs/answers.tsv", "a") as f:
                if not f.tell():
                    f.write("time\tmachine\tanswers\n")
                f.writelines(f"{now:.0f}\t{n}\t{u:d}\n" for n, u in up.items())

    def due(lanes, procs):
        last = (rows(f"{state}/workflow-check.tsv") or [None])[-1]
        if not last:
            yield "workflow check", "none was made yet: start a session with the brief scripts/dev/workflow-check.md"
            return
        age = now - time.mktime(time.strptime(last[0], "%Y-%m-%dT%H:%M"))
        was, is_ = (dict(p.split("=", 1) for p in s.split()) for s in (last[1], setup(env)))
        changed = [k for k in was if k in is_ and was[k] != is_[k]]
        if age > 3 * DAY or age > DAY and changed:
            yield "workflow check", f"the last was {age / DAY:.0f} d ago{', and since then changed: ' + ', '.join(changed) if changed else ''}: " \
                                    "start a session with the brief scripts/dev/workflow-check.md"
    def red(lanes, procs):
        """red tells of a failure once it stood for two passes, as a rerun, which keeps the run's id, may be about to start; one followed by
        another run that passed is told too. What it remembers outlives the run in poll.py's file, which holds the newest 100 and some days of main's."""
        open_, told = kept.setdefault("red", {}), kept.setdefault("red_told", {})
        brief = []
        with contextlib.suppress(poll.Old):  # requests tells that
            for r in sorted(poll.read(env)["runs"], key=lambda r: r["id"]):
                name, branch = os.path.splitext(os.path.basename(r["path"]))[0], r["head_branch"] or ""
                by_hand = r["event"] == "workflow_dispatch" and (branch != "main" or r["display_title"] != name)  # a commit of an agent's
                if name in RED_ELSEWHERE or by_hand or r["event"] == "pull_request" or branch.startswith(("gate/", "try/")):
                    continue
                who = name if branch == "main" else f"{name} {branch}"
                f = open_.get(who, {"id": 0, "passes": 0})
                if r["status"] != "completed":
                    if r["id"] == f["id"] and f["passes"] < 2:
                        f["passes"] = -1  # it is being rerun: its new end starts the count again
                elif r["conclusion"] == "success" and r["id"] >= f["id"] > 0:
                    if r["id"] > f["id"] and f["passes"] < 2:
                        brief.append((who, f"{f['text']}; a later run passed"))
                    told[who] = max(told.get(who, 0), f["id"])
                    del open_[who]
                elif r["conclusion"] in ("failure", "timed_out", "startup_failure") and r["id"] > max(f["id"], told.get(who, 0)):
                    at = datetime.datetime.fromisoformat(r["run_started_at"].replace("Z", "+00:00")).astimezone().strftime("%m-%d %H:%M")
                    open_[who] = {"id": r["id"], "passes": f["passes"], "text": f"its run of {at} failed: gh run view {r['id']} --log-failed"}
        for f in open_.values():
            f["passes"] += 1
        keep()
        yield from brief
        yield from ((who, f["text"]) for who, f in open_.items() if f["passes"] >= 2)

    def retried(lanes, procs):
        with contextlib.suppress(poll.Old):  # requests tells that
            snap = poll.read(env)
            for r in snap["runs"]:
                bad = snap.get("failed_before", {}).get(str(r["id"]))
                if bad and (r["head_branch"] or "").startswith("gate/") and r["status"] != "completed":
                    yield f"{r['head_branch']} {os.path.splitext(os.path.basename(r['path']))[0]}", \
                        f"{', '.join(f'{job} failed on attempt {n}' for job, n in bad)} of run {r['id']}, whose attempt {r['run_attempt']} is {r['status']}: " \
                        f"gh run view {r['id']} --attempt {bad[-1][1]} --log-failed"

    def unstarted(lanes, procs):
        with contextlib.suppress(poll.Old):  # requests tells that
            snap = poll.read(env)
            gates = [r for r in snap["runs"] if (r["head_branch"] or "").startswith("gate/")]
            for r in gates:
                since = now - datetime.datetime.fromisoformat(r["run_started_at"].replace("Z", "+00:00")).timestamp()
                if r["status"] != "queued" or (r.get("run_attempt") or 1) > 1 or since < STANDS or snap["jobs"].get(str(r["id"])) != []:
                    continue
                branch = [o for o in gates if o["head_branch"] == r["head_branch"]]
                others = [o for o in branch if o["path"] == r["path"] and o["head_sha"] == r["head_sha"] and o["id"] != r["id"]]
                if max(branch, key=lambda o: o["id"])["head_sha"] != r["head_sha"] or any(o["status"] != "completed" for o in others):
                    continue
                name = os.path.splitext(os.path.basename(r["path"]))[0]
                bad = [o for o in others if o["conclusion"] != "success"]
                if bad:
                    todo = f"its run {bad[0]['id']} ended {bad[0]['conclusion']}, so none counts: gh run view {bad[0]['id']}, and gh run rerun {bad[0]['id']} if it was no fault of the change"
                elif not others or max(o["id"] for o in others) < r["id"]:
                    todo = f"start another, which land.sh counts once it passes: gh workflow run {name} --ref {r['head_branch']}{' -f jobs=posix' * (name == 'posix')}"
                else:
                    continue
                yield f"{r['head_branch']} {name}", f"GitHub never started run {r['id']}, queued for {since / 60:.0f} min with no job: {todo}"

    return advice, machine, due, red, retried, unstarted


def registered(env):
    """registered returns {label: how many} of the runners GitHub has, on line or not; one with no label of the list counts under its own."""
    n, known = {}, runners(env)
    for r in poll.read(env)["runners"]:
        own = [l["name"] for l in r["labels"] if l["name"] not in ("self-hosted", "Linux", "macOS", "Windows", "X64", "ARM64")]
        c = next((l for l in own if l in known), " ".join(own) or "no label")
        n[c] = n.get(c, 0) + 1
    return n


def setup(env):
    """setup says which machines, workflows and runners there are, as "part=value ..."; a part that cannot be read is left out."""
    parts = {}
    for part, path in (("machines", "scripts/dev/machines"), ("hosted-jobs", "scripts/dev/hosted-jobs"), ("workflows", ".github/workflows")):
        p = subprocess.run(["git", "-C", env["main"], "rev-parse", "-q", "--verify", f"origin/main:{path}"], capture_output=True, text=True)
        if p.returncode == 0:
            parts[part] = p.stdout[:12]
    with contextlib.suppress(poll.Old):
        parts["runners"] = ",".join(f"{c.replace(' ', '+')}:{n}" for c, n in sorted(registered(env).items()))
    return " ".join(f"{k}={v}" for k, v in parts.items())


# ---------------------------------------------------------------- who listens

def listening(state):
    """listening says whether a lane.py listen is alive: it touches runs/listeners/<pid> every few seconds."""
    for path in glob.glob(f"{state}/runs/listeners/*"):
        with contextlib.suppress(OSError):
            os.kill(int(os.path.basename(path)), 0)
            if time.time() - os.path.getmtime(path) < 60:
                return True
        with contextlib.suppress(OSError):
            os.remove(path)
    return False


def listen(state, opened, silent):
    """listen prints the findings that came since somebody last listened, or waits for the next and prints that. opened says that some are
    open, which counts as news to the first listener ever; silent returns why the watchdog itself is silent, else ''."""
    path, heard, beat = f"{state}/findings.tsv", f"{state}/runs/heard", f"{state}/runs/listeners/{os.getpid()}"
    os.makedirs(os.path.dirname(beat), exist_ok=True)
    size = os.path.getsize(path) if os.path.exists(path) else 0
    at, was = poll.load(heard, None), silent()
    first = at is None
    if first or at > size:
        at = size
        poll.save(heard, at)
    try:
        while not (first and opened):
            with open(beat, "w"):
                pass
            text = b""
            with contextlib.suppress(OSError), open(path, "rb") as f:
                f.seek(at)
                text = f.read()
            text = text[:text.rfind(b"\n") + 1]
            if text:
                at += len(text)
                poll.save(heard, at)
            news = [l for l in text.decode(errors="replace").splitlines() if not l.split("\t")[-1].startswith("cleared after ")]
            if news or silent() and not was:
                print("\n".join(news or [silent()]))
                return
            time.sleep(2)
    finally:
        with contextlib.suppress(OSError):
            os.remove(beat)


def show(texts):
    """show puts the findings in one macOS notification."""
    with contextlib.suppress(OSError, subprocess.TimeoutExpired):
        subprocess.run(["osascript", "-e", "on run a", "-e", "display notification (item 1 of a) with title (item 2 of a)", "-e", "end run",
                        "; ".join(texts)[:230], f"rock-solid: {len(texts)} finding{'s' * (len(texts) > 1)}, and nobody listens"], capture_output=True, timeout=20)


if __name__ == "__main__":
    if len(sys.argv) != 3 or sys.argv[1] != "checked" or not os.path.isfile(sys.argv[2]):
        sys.exit(__doc__)
    import waits
    ENV = waits.ENV
    table = f"{ENV['state']}/workflow-check.tsv"
    since = waits.last_check() or time.time() - 3 * DAY
    line = [time.strftime("%Y-%m-%dT%H:%M"), setup(ENV), " ".join(f"{k}={v}" for k, v in waits.numbers(since, time.time())[0].items()), os.path.abspath(sys.argv[2])]
    with open(table, "a") as f:
        if not f.tell():
            f.write("time\tsetup\tnumbers\treport\n")
        f.write("\t".join(line) + "\n")
    print("\n".join(line))
