#!/usr/bin/env python3
"""gatecause.py RUN: why a gate's run failed, in a line: its first job with a failed step, that job's FAIL line and the command that replays it.
gate.yml's fail-fast cancels the run from the job that failed, so that job reads "cancelled" as the ones it ended do. For lane.py and land-after.sh."""
import json, re, subprocess, sys, time

import poll

FAIL = re.compile(r"\bFAIL\b\W*\w")
ENDED = ("failure", "timed_out", "startup_failure")


def ask(*a):
    """ask returns gh api's answer, asked three times at most, or raises OSError."""
    for i in range(3):
        time.sleep(2 * i)
        try:
            p = subprocess.run(["gh", "api", *a], capture_output=True, text=True, errors="replace", stdin=subprocess.DEVNULL, timeout=60)
        except subprocess.TimeoutExpired:
            continue
        if p.returncode == 0:
            return p.stdout
    raise OSError(f"GitHub does not give {a[-1]}")


def line(log):
    """line returns the log's line that names what failed, with its replay: the one that holds both, else the first FAIL line and the replay after it."""
    said = [re.sub(r"^\S+Z ", "", re.sub(r"\x1b\[[0-9;]*m", "", l)).strip() for l in log.splitlines()]
    fails = [i for i, l in enumerate(said) if FAIL.search(l) and "fails at main's tip too" not in l]
    whole = [said[i] for i in fails if ": go test " in said[i]]
    if whole:
        return whole[0]
    if fails:
        replay = next((l[l.index("replay: "):] for l in said[fails[0]:] if "replay: " in l), "")
        return f"{said[fails[0]]}{replay and '; ' + replay}"
    return next((l.removeprefix("##[error]") for l in said if l.startswith("##[error]")), "its log names no failure")


def cause(env, run):
    """cause returns why the run failed; raises OSError when GitHub does not say."""
    jobs = [json.loads(l) for l in ask("--paginate", "-q", ".jobs[] | tojson", f"repos/{env['repo']}/actions/runs/{run}/jobs?per_page=100").splitlines()]
    jobs = [j for j in jobs if j["name"] not in ("first", "gate")]  # the verdicts, which fail with any other
    failed = [(s.get("completed_at") or "", j["id"], j["name"]) for j in jobs for s in j.get("steps") or [] if s.get("conclusion") == "failure"]
    if failed:
        _, id_, name = min(failed)
        # Not gh run view --job --log: of a run that was rerun it prints the newest attempt's log, whichever job it is asked for.
        log = ask("--allow-escape-sequences", f"repos/{env['repo']}/actions/jobs/{id_}/logs")
        return f"{name} failed: {line(log)}"[:600]
    lost = [j["name"] for j in jobs if j["conclusion"] in ENDED]
    if lost:
        return f"{lost[0]} failed with no failed step: a lost runner, or its time was up"
    try:
        with open(f"{env['state']}/runs/cancelled.log") as f:
            by = [l.strip() for l in f if f"cancelled run {run} " in l]
    except OSError:
        by = []
    return f"no job failed, it was cancelled: {by[-1] if by else 'runs/cancelled.log does not say by whom'}"


def causes(env, runs, keep):
    """causes returns the causes of runs, poll.py's rows, each asked for once an attempt when keep holds: runs/gate-causes.json remembers them."""
    path, out = f"{env['state']}/runs/gate-causes.json", []
    known = poll.load(path, {})
    for r in runs:
        key = f"{r['id']} {r.get('run_started_at')}"
        if key not in known:
            try:
                known[key] = cause(env, r["id"])
            except (OSError, ValueError, KeyError) as e:
                out.append(f"the cause could not be read ({e}): scripts/dev/gatecause.py {r['id']}")
                continue
            if keep:
                poll.save(path, dict(list(known.items())[-200:]))
        out.append(known[key])
    return "; ".join(out)


if __name__ == "__main__":
    if len(sys.argv) != 2:
        sys.exit(__doc__)
    import waits
    try:
        print(cause(waits.ENV, sys.argv[1]))
    except OSError as e:
        sys.exit(f"gatecause: {e}")
