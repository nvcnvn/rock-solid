"""The job list of a run under way, asked of GitHub once for preempt.py and ci-supply.py together: each asked for every run each
minute, which with 28 runs took about 3,800 of the account's 5,000 API calls an hour (2026-12-22)."""
import json, os, time

FRESH = 55  # under preempt-loop.sh's minute, so each of its passes sees new lists
FRESH_STARTED = 240  # a try run whose jobs have all started: they can only end, and a run that ended leaves the run list


def pages(text):
    """pages returns the values in the output of gh api --paginate, which joins them with nothing between."""
    dec, at, out = json.JSONDecoder(), 0, []
    while (at := at + len(text[at:]) - len(text[at:].lstrip())) < len(text):
        v, at = dec.raw_decode(text, at)
        out.append(v)
    return out


def jobs(env, rid, workflow, gh):
    """jobs returns run rid's jobs, from runs/jobs/ while fresh; gh runs its arguments and returns their output, "" when refused.
    A refused or cut answer is [] and is not kept."""
    path = f"{env['state']}/runs/jobs/{rid}.json"
    try:
        age = time.time() - os.path.getmtime(path)
        with open(path) as f:
            kept = json.load(f)
        started = workflow == "try" and kept and all(j["status"] == "in_progress" for j in kept)
        if 0 <= age < (FRESH_STARTED if started else FRESH):
            return kept
    except (OSError, ValueError):
        pass
    try:
        got = pages(gh(["gh", "api", "--paginate", f"repos/{env['repo']}/actions/runs/{rid}/jobs?per_page=100"]))
    except ValueError:
        got = []
    if not got:
        return []
    all_jobs = [j for p in got for j in p.get("jobs", [])]
    d = os.path.dirname(path)
    os.makedirs(d, exist_ok=True)
    for old in os.scandir(d):
        try:
            if time.time() - old.stat().st_mtime > 86400:
                os.remove(old)
        except OSError:
            pass
    tmp = f"{path}.{os.getpid()}"
    with open(tmp, "w") as f:
        json.dump(all_jobs, f)
    os.replace(tmp, path)
    return all_jobs
