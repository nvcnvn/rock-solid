"""How GitHub's runs stand, asked by one: preempt.py --act calls poll each minute (preempt-loop.sh) and every other script reads runs/github.json:
{at, runs, jobs: {run id: [job]}, failed_before: {run id: [job's name, attempt]} (of a run under way that is a rerun, the jobs that failed), runners, mac_runners (the variable MAC_RUNNERS), pulls (open ones' branches), left, reset (of the
account's 5,000 requests an hour), hours: {hour: [requests that count, answers "not modified", which do not]}}. A dozen scripts that each asked for
every run took 140 requests a minute at 47 runs (2026-12-22). runs holds the newest 100, every queued or running one, and those of main and the gate/ branches
of 4 days; jobs those of the runs not completed. A reader that finds the file OLD waits: it never asks by itself.
A cloud machine has no such loop, and cannot read the Mac's file: there every read first asks through refresh, which lets one ask a minute, whoever and
however many they are; so does this file run as a program. GitHub refuses a cloud session the runners and MAC_RUNNERS, which stay empty there."""
import concurrent.futures, fcntl, json, os, re, subprocess, sys, time

OLD, EACH = 180, int(os.environ.get("POLL_EACH") or 60)
with open(os.path.join(os.path.dirname(os.path.realpath(__file__)), "hosted-jobs")) as f:
    HOSTED_JOBS = int(os.environ.get("HOSTED_JOBS") or f.read())  # the hosted jobs the account runs at once; gate-plan.sh reads it too
HELD_BACK = ("models", "sqlite", "sweep")  # workflows whose queued hosted jobs, past their max-parallel, wait on the run, not for a runner
FEW = 300  # requests left this hour: the rest is for pushes, dispatches and land.sh
TRY_STARTED = 240  # a try run whose jobs have all started: they can only end, and a run that ended leaves the active ones
KEEP, KEPT = 4 * 86400, ("gate/", "main")  # main's too: a nightly of hours ends when the newest 100 have left it behind
RUN = ("id", "path", "name", "display_title", "event", "head_branch", "head_sha", "status", "conclusion", "created_at", "run_started_at", "run_attempt")
JOB = ("id", "run_id", "name", "status", "conclusion", "labels", "created_at", "started_at", "completed_at", "run_attempt")


class Refused(Exception):
    """Refused is GitHub giving no usable answer to one request, which leaves the file as it was."""


class Old(Exception):
    """Old is a file missing or too old to decide on."""


def load(path, default):
    try:
        with open(path) as f:
            return json.load(f)
    except (OSError, ValueError):
        return default


def save(path, obj):
    with open(f"{path}.{os.getpid()}", "w") as f:
        json.dump(obj, f)
    os.replace(f.name, path)


def read(env):
    """read returns the file, or raises Old, saying why."""
    if env.get("cloud"):
        refresh(env)
    path = f"{env['state']}/runs/github.json"
    snap = load(path, None)
    if snap and time.time() - snap["at"] <= OLD:
        return snap
    try:
        with open(path + ".err") as f:
            why = f.read().strip()
    except OSError:
        why = "is preempt-loop.sh running? scripts/dev/loops.sh status"
    age = f"{(time.time() - snap['at']) / 60:.0f} min old" if snap else "missing"
    raise Old(f"runs/github.json is {age}: {why}")


def pick(keys):
    return lambda v: {k: v.get(k) for k in keys}


class Asker:
    """Asker asks GitHub, naming the answer it has, and counts what that costs."""

    def __init__(self, env, state):
        self.repo, self.had, self.has = env["repo"], state.get("answers", {}), {}
        self.asked = self.unchanged = 0
        self.left, self.reset = 5000, 0

    def get(self, path, trim):
        """get returns trim of the answer, None for a 404."""
        etag, body = self.had.get(path, (None, None))
        try:
            p = subprocess.run(["gh", "api", "-i"] + (["-H", f"If-None-Match: {etag}"] if etag else []) + [f"repos/{self.repo}/{path}"],
                               capture_output=True, text=True, timeout=60)
        except (OSError, subprocess.TimeoutExpired) as e:
            raise Refused(f"{path}: {e}"[:200])
        head, _, text = p.stdout.replace("\r", "").partition("\n\n")
        code = re.match(r"HTTP/\S+ (\d+)", head)
        code = int(code[1]) if code else 0
        said = dict(l.lower().split(": ", 1) for l in head.splitlines() if ": " in l)
        if "x-ratelimit-remaining" in said:
            self.left, self.reset = int(said["x-ratelimit-remaining"]), int(said.get("x-ratelimit-reset", 0))
        if code == 304 and etag:
            self.unchanged += 1
        else:
            self.asked += 1
            if code == 404:
                return None
            try:
                if code != 200:
                    raise ValueError(p.stderr.strip().split("\n")[0] or f"answer {code}")
                # The header is lower-cased above; a tag is not.
                etag, body = re.search(r"(?mi)^etag: (.*)$", head), trim(json.loads(text))
            except (ValueError, KeyError, TypeError, AttributeError) as e:
                raise Refused(f"{path}: {e}"[:200])
            etag = etag and etag[1]
        if etag:
            self.has[path] = [etag, body]
        return body

    def jobs(self, rid, of=""):
        """jobs returns all jobs of a run's latest attempt, or of every one with of="&filter=all"."""
        got, page = [], 1
        while True:
            a = self.get(f"actions/runs/{rid}/jobs?per_page=50&page={page}{of}", lambda b: [b["total_count"], [pick(JOB)(j) for j in b["jobs"]]])
            got += a[1] if a else []
            if not a or not a[1] or len(got) >= a[0]:
                return got
            page += 1


def poll(env):
    """poll asks GitHub how everything stands, writes the file and returns it, or raises Refused and leaves it: an answer of a part is none, one run's job list aside."""
    path, now = f"{env['state']}/runs/github.json", time.time()
    was, state = load(path, {}), load(path + ".state", {})
    ask, hours = Asker(env, state), state.get("hours", {})
    try:
        if state.get("left", FEW) < FEW and now < state.get("reset", 0):
            raise Refused(f"{state['left']} requests left until {time.strftime('%H:%M', time.localtime(state['reset']))}")
        runs_of = lambda b: [pick(RUN)(r) for r in b["workflow_runs"]]
        active = {r["id"]: r for st in ("queued", "in_progress", "pending") for r in ask.get(f"actions/runs?status={st}&per_page=100", runs_of) or []}
        newest = {r["id"]: r for r in ask.get("actions/runs?per_page=100", runs_of) or []}
        if not newest:
            raise Refused("no runs in the answer")
        since = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(now - KEEP))
        runs = {r["id"]: r for r in was.get("runs", []) if (r["head_branch"] or "").startswith(KEPT) and r["created_at"] > since
                and not (r["status"] == "completed" and r["path"].endswith("/try.yml"))}
        for rid, r in runs.items():
            if r["status"] != "completed" and rid not in active and rid not in newest:
                try:
                    runs[rid] = ask.get(f"actions/runs/{rid}", pick(RUN)) or dict(r, status="completed", conclusion="cancelled")
                except Refused:  # as below, one run stops nobody: it is asked for again at the next pass
                    pass
        runs |= active | newest
        runners = not env.get("cloud") and ask.get("actions/runners?per_page=100", lambda b: [pick(("name", "status", "busy", "labels"))(r) for r in b["runners"]])
        pulls = ask.get("pulls?state=open&per_page=100", lambda b: [p["head"]["ref"] for p in b])
        mac = not env.get("cloud") and ask.get("actions/variables/MAC_RUNNERS", lambda b: b["value"])
        jobs, at, ids = {}, {}, []
        for r in runs.values():
            rid = str(r["id"])
            kept = was.get("jobs", {}).get(rid)
            if r["status"] == "completed":
                continue
            if r["path"].endswith("/try.yml") and kept and all(j["status"] == "in_progress" for j in kept) \
                    and now - was["jobs_at"].get(rid, 0) < TRY_STARTED:
                jobs[rid], at[rid] = kept, was["jobs_at"][rid]
                for k in [k for k in ask.had if k.startswith(f"actions/runs/{rid}/")]:
                    ask.has[k] = ask.had[k]
            else:
                ids.append(rid)
        def asked(rid):
            try:
                return ask.jobs(rid)
            except Refused as e:
                return e

        with concurrent.futures.ThreadPoolExecutor(6) as pool:
            got = dict(zip(ids, pool.map(asked, ids)))
        failed_before = {}
        for r in runs.values():
            if r["status"] != "completed" and (r.get("run_attempt") or 1) > 1:
                try:
                    bad = [[j["name"], j["run_attempt"]] for j in ask.jobs(r["id"], "&filter=all")
                           if j["conclusion"] in ("failure", "timed_out") and j["run_attempt"] < r["run_attempt"]]
                except Refused:  # as below, one run's list stops nobody
                    bad = was.get("failed_before", {}).get(str(r["id"]))
                if bad:
                    failed_before[str(r["id"])] = bad
        refused = [rid for rid, js in got.items() if isinstance(js, Refused)]
        for rid, js in got.items():
            jobs[rid], at[rid] = js, now
            if rid in refused:
                # One run's list that GitHub keeps refusing stops nobody: its last one stands. Two refused are GitHub's trouble, not a run's.
                if len(refused) > 1 or rid not in was.get("jobs", {}):
                    raise js
                jobs[rid], at[rid] = was["jobs"][rid], was["jobs_at"][rid]
    except Refused as e:
        with open(path + ".err", "w") as f:
            f.write(f"{time.strftime('%H:%M')} {e}\n")
        ask.has = ask.had | ask.has
        raise
    finally:
        h = time.strftime("%Y-%m-%dT%H", time.localtime(now))
        n = hours.get(h, [0, 0])
        hours = dict(sorted((hours | {h: [n[0] + ask.asked, n[1] + ask.unchanged]}).items())[-24:])
        if ask.asked + ask.unchanged:
            save(path + ".state", {"answers": ask.has, "hours": hours, "left": ask.left, "reset": ask.reset})
    # GitHub lists two try runs of 2026-12-07 as queued for good, with no job, and refuses to cancel them.
    day = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(now - 86400))
    runs = {i: r for i, r in runs.items() if r["status"] != "queued" or jobs[str(i)] or r["run_started_at"] > day}
    snap = {"at": now, "runs": sorted(runs.values(), key=lambda r: -r["id"]), "jobs": jobs, "jobs_at": at, "failed_before": failed_before, "runners": runners or [], "pulls": pulls or [],
            "mac_runners": mac or "", "left": ask.left, "reset": ask.reset, "hours": hours}
    save(path, snap)
    if os.path.exists(path + ".err"):
        os.remove(path + ".err")
    return snap


def refresh(env):
    """refresh makes a pass unless one was made, or refused, in the last minute; those who come meanwhile wait for it."""
    asked = f"{env['state']}/runs/github.json.asked"
    with open(asked, "a+") as f:
        fcntl.flock(f, fcntl.LOCK_EX)
        f.seek(0)
        if 0 <= time.time() - float(f.read() or 0) < EACH:
            return
        f.truncate(0)
        f.write(str(time.time()))
        f.flush()
        try:
            poll(env)
        except Refused:
            pass  # read says why, once the file is old


if __name__ == "__main__":
    ENV = dict(l.split("=", 1) for l in subprocess.run([os.path.join(os.path.dirname(os.path.abspath(__file__)), "env.sh")],
                                                       capture_output=True, text=True, check=True).stdout.splitlines())
    if not ENV["cloud"]:
        sys.exit("poll.py: on the Mac preempt-loop.sh makes the passes")
    refresh(ENV)
