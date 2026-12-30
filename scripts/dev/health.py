#!/usr/bin/env python3
"""health.py [--hours 6] [--end 2026-12-08T18:00+07:00] [--dry]: test-pipeline health for the window ending --end (default now).
Appends one row to runs/pipeline-health.tsv (--dry: don't) and prints at most 6 lines: the row in words, then FLAGs (a fixed
threshold crossed, or over 1.5x its median in the last 7 days of rows). Run every 6 hours; ~45 s; needs gh and ssh (the list of machines).
Sources: GitHub runs created 8 h before the window to its end and their jobs (a 502 is retried once; failures count in `missing`),
main's commits (landed = the gate's sha is on main), runs/run-queue.tsv, res histories of the Mac and every machine reached by ssh (an
unreachable host is skipped and named), runs/ci-util.tsv (runners online), subagent transcripts (agent_wall_h, first to last).
Gate = runs on gate/* branches. Time to first failure (ttf) = a failed push's run attempt start -> its first failed check step. Job queue = created -> started (or cancelled, or now). agent_q_h = boxrun waits + res waits of
rock-solid runs (not boxrun, fleet or the rs-mac runners) + GitHub queue of tryrun and deeprun runs, summed over calls. It misses
tryrun's wait before dispatch ("gates come first") and waits abandoned before a start (boxrun and res log only runs that started).
"""
import argparse, concurrent.futures as cf, glob, json, math, os, statistics, subprocess, time
from datetime import datetime, timezone, timedelta

from machines import machines, runners

ENV = dict(l.split("=", 1) for l in subprocess.run([os.path.join(os.path.dirname(os.path.abspath(__file__)), "env.sh")],
                                                   capture_output=True, text=True, check=True).stdout.splitlines())
H = ENV["state"]
PROJ = os.path.dirname(H)
REPO = ENV["repo"]
TSV = f"{H}/runs/pipeline-health.tsv"
for _f in ("ci-util.tsv", "run-queue.tsv"):  # none yet on a new machine
    open(f"{H}/runs/{_f}", "a").close()
TZ = timezone(timedelta(hours=7))
MACHINES, SELF_HOSTED = machines(ENV), runners(ENV)
HOSTS = {n: m.ssh for n, m in MACHINES.items() if m.reach in ("lent", "server")}
COLS = ("end hours gates_pushed gates_landed gates_failed landable_med_m landable_p90_m "
        "q_hosted_med_m q_hosted_p90_m q_rsmac_med_m q_rsmac_p90_m q_sys2_med_m q_sys2_p90_m q_sys2gate_med_m q_sys2gate_p90_m "
        "hosted_h_gate hosted_h_models hosted_h_try hosted_h_sweep hosted_h_other hosted_h_gate_failed "
        "idle_selfhosted_h longest_gate_job_m longest_gate_job agent_q_h agent_wall_h agent_q_detail never_started "
        "daytime_nightly missing ttf_med_m ttf_p90_m").split()
TRENDED = ("landable_med_m ttf_p90_m q_hosted_p90_m q_rsmac_p90_m q_sys2_p90_m q_sys2gate_p90_m hosted_h_gate_failed idle_selfhosted_h "
           "agent_q_h never_started").split()
missing = []


def ts(s):
    return datetime.fromisoformat(s).timestamp() if s else None


def gh(path):
    for _ in (1, 2):
        try:
            p = subprocess.run(["gh", "api", path], capture_output=True, text=True, timeout=90)
        except subprocess.TimeoutExpired:
            continue
        if p.returncode == 0:
            return json.loads(p.stdout)
    missing.append(path.split("?")[0].removeprefix(f"repos/{REPO}/"))
    return None


def pages(path, key, size=100):
    out, n = [], 1
    while True:
        d = gh(f"{path}&per_page={size}&page={n}")
        if d is None:
            return out
        out += d[key] if isinstance(d, dict) else d
        if len(d[key] if isinstance(d, dict) else d) < size:
            return out
        n += 1


def iso(t):
    return datetime.fromtimestamp(t, timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


def pct(v, p):
    v = sorted(v)
    return v[min(len(v) - 1, math.ceil(p * len(v)) - 1)] if v else None


def res_history(host):
    if host == "mac":
        with open(os.path.expanduser("~/.cache/claude-res/history.jsonl")) as f:
            return f.read()
    if not HOSTS[host]:
        raise OSError(f"no {host} line in dev-hosts")
    p = subprocess.run(HOSTS[host] + ["cat ~/.cache/claude-res/history.jsonl"], capture_output=True, text=True, timeout=40)
    if p.returncode:
        raise OSError(f"{host} unreachable")
    return p.stdout


def transcript_span(path):
    first = last = None
    with open(path, "rb") as f:
        for _, line in zip(range(30), f):
            first = first or json.loads(line).get("timestamp")
        f.seek(max(0, os.path.getsize(path) - 65536))
        for line in f.read().splitlines()[1:] or []:
            try:
                last = json.loads(line).get("timestamp") or last
            except ValueError:
                pass
    return ts(first), ts(last or first)


def kind(r):
    if (r["head_branch"] or "").startswith("gate/"):
        return "gate"
    w = r["name"].split()[0]
    return "sweep" if w.startswith("sweep") else w if w in ("models", "try") else "other"


def ref(r):
    """Dispatched runs carry main as head_branch and name their branch in the run name; older ones the other way round."""
    return f"{r['name']} {r['head_branch']}"


def job_class(j):
    lab = j.get("labels") or []
    if "self-hosted" not in lab:
        return "hosted"
    return next((k for k in SELF_HOSTED if k in lab), "self-other")


def measure(start, end, now):
    pool = cf.ThreadPoolExecutor(16)
    hist_f = {h: pool.submit(res_history, h) for h in ("mac", *HOSTS)}
    main_f = pool.submit(pages, f"repos/{REPO}/commits?sha=main&since={iso(start - 86400)}", None)
    runs = pages(f"repos/{REPO}/actions/runs?created={iso(start - 8 * 3600)}..{iso(end)}", "workflow_runs")
    # 100 jobs a page 502s on big runs.
    jobs_f = {r["id"]: pool.submit(pages, f"repos/{REPO}/actions/runs/{r['id']}/jobs?filter=all", "jobs", 50) for r in runs}
    main = {c["sha"] for c in main_f.result()}
    clip = lambda a, b: max(0.0, min(b, end) - max(a, start))
    inwin = lambda t: start <= t < end
    row, notes = {}, []

    jobs = []  # (run, job, class, created, started or None, ended)
    for r in runs:
        for j in jobs_f[r["id"]].result():
            if j["conclusion"] == "skipped":
                continue
            c, done = ts(j["created_at"]), ts(j["completed_at"])
            s = ts(j["started_at"]) if j["runner_name"] else None
            jobs.append((r, j, job_class(j), c, s, done or now))

    # Gate pushes, by branch and sha.
    pushes = {}
    for r in runs:
        if kind(r) == "gate" and r["event"] == "push":
            pushes.setdefault((r["head_branch"], r["head_sha"]), []).append(r)
    pushes = {k: rs for k, rs in pushes.items() if inwin(min(ts(r["created_at"]) for r in rs))}
    landable, failed = [], 0
    for (b, sha), rs in pushes.items():
        # A failed check job cancels its own gate run (gate.yml), whose conclusion is then cancelled.
        ids = {r["id"] for r in rs}
        failed += any(r["conclusion"] in ("failure", "timed_out") for r in rs) or \
            any(j["conclusion"] in ("failure", "timed_out") for r2, j, *_ in jobs if r2["id"] in ids)
        if sha in main and all(r["status"] == "completed" for r in rs):
            ends = [ts(j["completed_at"]) for r2, j, *_ in jobs if r2["id"] in {r["id"] for r in rs} and j["completed_at"]]
            landable.append((max(ends) - min(ts(r["created_at"]) for r in rs)) / 60)
    row.update(gates_pushed=len(pushes), gates_landed=sum(sha in main for _, sha in pushes), gates_failed=failed,
               landable_med_m=pct(landable, .5), landable_p90_m=pct(landable, .9))
    # Time to first failure of a failed gate push: from its run attempt's first job to the end of the first failed step of a
    # check job (no verdict). A failed job cancels its run, so the job itself reads cancelled; its step reads failure.
    ttf = []
    for rs in pushes.values():
        ids = {r["id"] for r in rs}
        first = {}
        for r2, j, k, c, *_ in jobs:
            if r2["id"] in ids:
                a = (r2["id"], j.get("run_attempt"))
                first[a] = min(first.get(a, c), c)
        ends = [ts(st["completed_at"]) - first[(r2["id"], j.get("run_attempt"))] for r2, j, *_ in jobs if r2["id"] in ids and j["name"] not in ("first", "gate")
                for st in j.get("steps") or [] if st.get("conclusion") == "failure" and st.get("completed_at")]
        if ends:
            ttf.append(min(ends) / 60)
    row.update(ttf_med_m=pct(ttf, .5), ttf_p90_m=pct(ttf, .9))

    # Gate job queue by runner class; hosted slot-hours by workflow.
    for cls, col in (("hosted", "hosted"), ("rs-mac", "rsmac"), ("sys2", "sys2"), ("sys2-gate", "sys2gate")):
        q = [((s or e) - c) / 60 for r, j, k, c, s, e in jobs if k == cls and kind(r) == "gate" and inwin(c)]
        row[f"q_{col}_med_m"], row[f"q_{col}_p90_m"] = pct(q, .5), pct(q, .9)
    for w in ("gate", "models", "try", "sweep", "other"):
        row[f"hosted_h_{w}"] = sum(clip(s, e) for r, j, k, c, s, e in jobs if s and k == "hosted" and kind(r) == w) / 3600
    row["hosted_h_gate_failed"] = sum(clip(s, e) for r, j, k, c, s, e in jobs if s and k == "hosted" and kind(r) == "gate"
                                      and r["conclusion"] in ("failure", "cancelled", "timed_out")) / 3600

    # Self-hosted runner-minutes idle while a hosted gate job was queued, counting only what the gate plan could have
    # given a job (scripts/gate-plan.sh): rs-mac one runner per 4 cpu free in the Mac's ledger, less runners' and fleet
    # entries as mac-runners.sh's heartbeat counts it; sys2 not while a conform or conform-explore run is active;
    # sys2-gate never (changes, plan, lint and gate only). Online counts from ci-util.tsv's samples. The plan places a
    # gate's jobs when it plans, so this is the most a perfect plan could have used, not what one at plan time would.
    n = int((end - start) // 60)
    gate_q, conform, macused = [0] * n, [0] * n, [0.0] * n
    busy = {k: [0] * n for k in SELF_HOSTED}
    span = lambda a, b: range(max(0, int((a - start) // 60)), min(n, int((b - start) // 60) + 1))
    for r, j, k, c, s, e in jobs:
        if kind(r) == "gate" and k == "hosted":
            for i in span(c, s or e):
                gate_q[i] += 1
        if r["name"] in ("conform", "conform-explore"):
            for i in span(c, e):
                conform[i] = 1
        if s and k in busy:
            for i in span(s, e):
                busy[k][i] += 1
    try:
        for line in hist_f["mac"].result().splitlines():
            x = json.loads(line)
            if x.get("started") and "gh-runner" not in x["name"] and "rock-solid fleet:" not in x["name"]:
                for i in span(x["started"], x["ended"]):
                    macused[i] += x["cpu"]
    except OSError:
        pass
    util = []
    with open(f"{H}/runs/ci-util.tsv") as f:
        for line in f:
            p = line.split("\t")
            if p[0] != "time":
                util.append((datetime.strptime(p[0], "%Y-%m-%dT%H:%M%z").timestamp(), int(p[3]), int(p[5])))
    idle = {"rs-mac": 0.0, "sys2": 0.0}
    for i in range(n):
        if not gate_q[i]:
            continue
        t = start + 60 * i
        u = min(util, key=lambda x: abs(x[0] - t), default=None)
        on = {"rs-mac": u[1], "sys2": u[2]} if u and abs(u[0] - t) < 1800 else SELF_HOSTED
        allowed = {"rs-mac": min(on["rs-mac"], SELF_HOSTED["rs-mac"], int(max(0, MACHINES["mac"].cpu - macused[i]) // 4)),
                   "sys2": 0 if conform[i] else min(on["sys2"], SELF_HOSTED["sys2"])}
        for k in idle:
            idle[k] += max(0, allowed[k] - busy[k][i]) / 60
    row["idle_selfhosted_h"] = sum(idle.values())
    idle_detail = ", ".join(f"{k} {v:.1f}" for k, v in idle.items() if v >= .05)

    gj = [(e - s, j, k) for r, j, k, c, s, e in jobs if s and kind(r) == "gate" and inwin(s)]
    if gj:
        d, j, k = max(gj, key=lambda x: x[0])
        row["longest_gate_job_m"], row["longest_gate_job"] = d / 60, f"{j['name']} on {j['runner_name']} ({k})"

    # Agents' test queue.
    q = {"boxrun": 0.0, "res": 0.0, "try/deep": 0.0}
    with open(f"{H}/runs/run-queue.tsv") as f:
        for line in f:
            p = line.split("\t")
            if p[0].isdigit() and p[1].isdigit():
                q["boxrun"] += clip(int(p[0]), int(p[1]))
    for h, fut in hist_f.items():
        try:
            for line in fut.result().splitlines():
                x = json.loads(line)
                if "rock-solid" in x["name"] and not any(w in x["name"] for w in ("fleet", "boxrun", "gh-runner")):
                    q["res"] += clip(x["asked"], x["started"])
        except (OSError, subprocess.TimeoutExpired) as err:
            missing.append(f"{h} res history ({err})")
    for r in runs:
        if kind(r) in ("try", "models") and "try/" in ref(r) and "-box-" not in ref(r):
            st = [s for r2, j, k, c, s, e in jobs if r2 is r and s]
            q["try/deep"] += clip(ts(r["created_at"]), min(st) if st else ts(r["updated_at"]) if r["status"] == "completed" else now)
    row["agent_q_h"] = sum(q.values()) / 3600
    row["agent_q_detail"] = " ".join(f"{k}={v / 3600:.1f}" for k, v in q.items())
    wall = 0.0
    for p in glob.glob(f"{PROJ}/*/subagents/agent-*.jsonl"):
        if os.path.getmtime(p) >= start:
            a, b = transcript_span(p)
            if a:
                wall += clip(a, b)
    row["agent_wall_h"] = wall / 3600

    # Runs created in the window that never got a runner (cancelled while queued, or queued still), sweeps aside.
    started = {r["id"] for r, j, k, c, s, e in jobs if s}
    ns = [kind(r) for r in runs if inwin(ts(r["created_at"])) and kind(r) != "sweep" and r["id"] not in started
          and jobs_f[r["id"]].result()]
    row["never_started"] = len(ns)
    ns_detail = ", ".join(f"{k} {ns.count(k)}" for k in sorted(set(ns)))

    # Nightly work (schedule, or a full models run) active 01:00-17:00 UTC. Not seeds-main, which runs in daytime's empty
    # windows by design (scripts/seeds-full-due.sh), nor the sweep.
    day = []
    for r in runs:
        if (r["event"] == "schedule" and kind(r) != "sweep" and r["name"] != "seeds-main") or (kind(r) == "models" and "try/" not in ref(r)):
            sp = [(s, e) for r2, j, k, c, s, e in jobs if r2 is r and s]  # updated_at moves long after a run ends
            if not sp:
                continue
            a, b = min(x[0] for x in sp), max(x[1] for x in sp)
            for d0 in range(int(start // 86400) * 86400, int(end) + 1, 86400):
                if clip(max(a, d0 + 3600), min(b, d0 + 17 * 3600)) > 300:
                    day.append(f"{r['name']}#{r['id']}({r['event']})")
                    break
    row["daytime_nightly"] = " ".join(day)
    pool.shutdown()
    row["missing"] = len(missing)
    return row, dict(idle=idle_detail, ns=ns_detail)


def fmt(v):
    return "" if v is None else f"{v:.1f}" if isinstance(v, float) else str(v)


def num(v):
    try:
        return float(v)
    except (TypeError, ValueError):
        return None


def flags(row, end):
    out, hist = [], []
    if os.path.exists(TSV):
        with open(TSV) as f:
            hdr = None
            for line in f:
                if line.startswith("#"):
                    continue
                p = line.rstrip("\n").split("\t")
                if hdr is None:
                    hdr = p
                    continue
                r = dict(zip(hdr, p))
                t = ts(r["end"])
                if end - 7 * 86400 <= t < end:
                    hist.append(r)
    fixed = {"landable_med_m": (60, "push->landable median {v:.0f} m > 60"),
             "idle_selfhosted_h": (1, "self-hosted idle and usable by the plan while a hosted gate job queued {v:.1f} h > 1")}
    for c in ("q_hosted_p90_m", "q_rsmac_p90_m", "q_sys2_p90_m", "q_sys2gate_p90_m"):
        fixed[c] = (30, c[2:-6] + " gate job queue p90 {v:.0f} m > 30")
    for c, (lim, msg) in fixed.items():
        if row.get(c) is not None and row[c] > lim:
            out.append(msg.format(v=row[c]))
    gate_h = row["hosted_h_gate"]
    if gate_h and row["hosted_h_gate_failed"] > .2 * gate_h:
        out.append(f"failed/cancelled gates used {row['hosted_h_gate_failed']:.1f} of {gate_h:.1f} gate hosted h (> 20%)")
    if row["daytime_nightly"]:
        out.append(f"nightly work active 01-17 UTC: {row['daytime_nightly']}")
    if row["agent_wall_h"] and row["agent_q_h"] > .25 * row["agent_wall_h"]:
        out.append(f"agent test queue {row['agent_q_h']:.1f} h > 25% of {row['agent_wall_h']:.1f} agent h")
    for c in TRENDED:
        past = [x for x in (num(r.get(c)) for r in hist) if x is not None]
        v = row.get(c)
        if len(past) >= 4 and v is not None and statistics.median(past) > 0 and v > 1.5 * statistics.median(past):
            out.append(f"{c} {v:.1f} > 1.5x its 7-day median {statistics.median(past):.1f}")
    return out


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--hours", type=float, default=6)
    ap.add_argument("--end")
    ap.add_argument("--dry", action="store_true")
    a = ap.parse_args()
    now = time.time()
    end = min(now, ts(a.end)) if a.end else now
    start = end - a.hours * 3600
    row, extra = measure(start, end, now)
    row.update(end=datetime.fromtimestamp(end, TZ).isoformat(timespec="minutes"), hours=a.hours)
    fl = flags(row, end)
    if not a.dry:
        new = not os.path.exists(TSV)
        if not new:
            with open(TSV) as f:
                lines = f.readlines()
            i = next(n for n, l in enumerate(lines) if not l.startswith("#"))
            if lines[i] != "\t".join(COLS) + "\n":
                lines[i] = "\t".join(COLS) + "\n"  # columns are only ever added at the end: old rows stay aligned
                with open(TSV, "w") as f:
                    f.writelines(lines)
        with open(TSV, "a") as f:
            if new:
                f.write("# health.py rows; see its docstring for sources and what agent_q_h misses. Times in minutes (_m) or hours (_h).\n")
                f.write("\t".join(COLS) + "\n")
            f.write("\t".join(fmt(row.get(c)) for c in COLS) + "\n")
    g = lambda c, p=0: "-" if row.get(c) is None else f"{row[c]:.{p}f}"
    w0 = datetime.fromtimestamp(start, TZ).strftime("%m-%d %H:%M")
    print(f"{w0}-{datetime.fromtimestamp(end, TZ):%H:%M} +07: gates {row['gates_pushed']} pushed, {row['gates_landed']} landed, "
          f"{row['gates_failed']} failed (time to first failure median {g('ttf_med_m')} m, p90 {g('ttf_p90_m')} m); "
          f"push->landable median {g('landable_med_m')} m, p90 {g('landable_p90_m')} m; "
          f"longest gate job {g('longest_gate_job_m')} m: {row.get('longest_gate_job', '-')}")
    print(f"gate job queue median/p90 m: hosted {g('q_hosted_med_m')}/{g('q_hosted_p90_m')}, rs-mac {g('q_rsmac_med_m')}/"
          f"{g('q_rsmac_p90_m')}, sys2 {g('q_sys2_med_m')}/{g('q_sys2_p90_m')}, sys2-gate {g('q_sys2gate_med_m')}/{g('q_sys2gate_p90_m')}; "
          f"self-hosted idle and usable while a hosted gate job queued {g('idle_selfhosted_h', 1)} h ({extra['idle'] or 'none'})")
    print(f"hosted h: gate {g('hosted_h_gate', 1)} (failed/cancelled {g('hosted_h_gate_failed', 1)}), models {g('hosted_h_models', 1)}, "
          f"try {g('hosted_h_try', 1)}, sweep {g('hosted_h_sweep', 1)}, other {g('hosted_h_other', 1)}")
    print(f"agents: test queue {g('agent_q_h', 1)} h ({row['agent_q_detail']}) of {g('agent_wall_h', 1)} agent h; "
          f"runs never started {row['never_started']} ({extra['ns'] or 'none'}); missing {row['missing']}"
          + (f": {', '.join(missing[:4])}" if missing else ""))
    if len(fl) > 2:
        fl = [fl[0], "; ".join(fl[1:])]
    for x in fl:
        print("FLAG: " + x)


if __name__ == "__main__":
    main()
