#!/usr/bin/env python3
"""report.py [--days 7] [--list]: where the build stands, for the user.
1. Open checklist items on origin/main: MVP (phases 1-6) and phase 7, per file, against --days ago (net rate, rough ETA).
2. Open GitHub issues.
3. Tests: health.py's last 24 h (push->landable, gate job queue waits, agents' test queue) and the median gate run time.
4. The issue "Test health": what each automatic test produced against its floor, and when that was last checked.
--list prints every open item's title under its file."""
import argparse, json, os, re, subprocess, statistics, sys
from datetime import datetime, timezone

import poll

ENV = dict(l.split("=", 1) for l in subprocess.run([os.path.join(os.path.dirname(os.path.abspath(__file__)), "env.sh")],
                                                   capture_output=True, text=True, check=True).stdout.splitlines())
REPO = ENV["main"]
GH = ENV["repo"]
ITEM = re.compile(r"^(\s*)- \[( |x)\] (?:\*\*(.+?)\*\*)?")


def sh(*a, **k):
    return subprocess.run(a, capture_output=True, text=True, cwd=REPO, **k).stdout


def items(rev):
    out = {}
    for f in sh("git", "ls-tree", "--name-only", f"{rev}:docs/checklist").split():
        if not f.startswith("phase-"):
            continue
        top, sub, done = [], 0, 0
        for line in sh("git", "show", f"{rev}:docs/checklist/{f}").splitlines():
            m = ITEM.match(line)
            if m and not m.group(1):
                if m.group(2) == "x":
                    done += 1
                else:
                    top.append(m.group(3) or line[6:60])
            elif m and m.group(2) == " ":
                sub += 1
        out[f[:-3]] = (top, sub, done)
    return out


def bucket(name):
    return "phase 7" if name.startswith("phase-7") else "MVP (1-6)"


def checklist(days, listing):
    sh("git", "fetch", "-q", "origin")
    now = items("origin/main")
    old_rev = sh("git", "rev-list", "-1", f"--before={days} days ago", "origin/main").strip()
    old = items(old_rev) if old_rev else {}
    print(f"Checklist on origin/main ({sh('git', 'rev-parse', '--short', 'origin/main').strip()}); open items, sub-items in ( ):")
    for b in ("MVP (1-6)", "phase 7"):
        tot = lambda d, i: sum(len(v[0]) if i == 0 else v[i] for k, v in d.items() if bucket(k) == b)
        n, s, o = tot(now, 0), tot(now, 1), tot(old, 0)
        closed = tot(now, 2) - tot(old, 2)
        added = n + closed - o
        eta = f"; at that close rate, ~{n * days / closed:.0f} days of work open" if closed > 0 and n else ""
        print(f"  {b}: {n} open ({s}); last {days} days {closed} closed, {added} added (was {o}){eta}")
        for k in sorted(now):
            t, sub, _ = now[k]
            if bucket(k) == b and (t or sub):
                d = len(t) - len(old.get(k, ([], 0, 0))[0])
                print(f"    {k}: {len(t)}" + (f" ({sub})" if sub else "") + (f"  [{d:+d}]" if d else ""))
                if listing:
                    for x in t:
                        print(f"      - {x}")


def asked(path):
    """asked returns GitHub's answer by its REST API: gh issue asks by GraphQL, which a cloud session is refused."""
    return json.loads(sh("gh", "api", f"repos/{GH}/{path}") or "[]")


def issues():
    j, page = [], 1
    while got := asked(f"issues?state=open&per_page=100&page={page}"):
        j += [i for i in got if "pull_request" not in i]
        page += 1
    labels = {}
    for i in j:
        for l in i["labels"] or [{"name": "(none)"}]:
            labels[l["name"]] = labels.get(l["name"], 0) + 1
    print(f"Open issues: {len(j)}" + ("  " + ", ".join(f"{k} {v}" for k, v in sorted(labels.items())) if labels else ""))


def tests():
    if ENV["cloud"]:
        print("Tests: the last 24 h are in health.py's state, on the Mac")
    else:
        print("Tests, last 24 h:")
    for line in "" if ENV["cloud"] else sh("python3", os.path.join(os.path.dirname(os.path.abspath(__file__)), "health.py"), "--hours", "24", "--dry").splitlines():
        if not line.startswith("FLAG") and not line.startswith("hosted h"):
            print("  " + line)
    runs = json.loads(sh("gh", "run", "list", "--repo", GH, "--workflow", "gate.yml", "--status",
                         "success", "--limit", "40", "--json", "createdAt,updatedAt") or "[]")
    p = lambda s: datetime.fromisoformat(s.replace("Z", "+00:00"))
    mins = sorted((p(r["updatedAt"]) - p(r["createdAt"])).total_seconds() / 60 for r in runs)
    if mins:
        print(f"  passing gate run, start to finish (last {len(mins)}): median {statistics.median(mins):.0f} m, "
              f"fastest {mins[0]:.0f} m, slowest {mins[-1]:.0f} m")
    try:
        live = [r for r in poll.read(ENV)["runs"] if r["path"].endswith("/gate.yml") and r["status"] == "in_progress"]
    except poll.Old as e:
        return print(f"  gates under way: {e}")
    now = datetime.now(timezone.utc)
    for r in live:
        print(f"  running: {r['head_branch']} for {(now - p(r['created_at'])).total_seconds() / 60:.0f} m")


def health():
    # Bugs the watch filed carry the label too.
    j = [i for i in asked("issues?labels=test-health&state=all&per_page=100") if "Last checked: " in (i["body"] or "")]
    m = re.search(r"Last checked: (\S+ \S+) UTC", j[0]["body"]) if j else None
    if not m:
        print("!!! TEST HEALTH: the watch has never reported (no issue labelled test-health with a date; or gh failed)")
        return
    age = datetime.now(timezone.utc) - datetime.fromisoformat(m.group(1)).replace(tzinfo=timezone.utc)
    if age.total_seconds() > 2 * 86400:
        print(f"!!! TEST HEALTH: THE WATCH IS BROKEN, last checked {age.days} days ago; the table below is stale")
    print(f"Test health, last checked {m.group(1)} UTC (issue #{j[0]['number']}):")
    for row in re.findall(r"^\| (OK|\*\*LOW\*\*) \| (.+?) \| (.+?) \| (.+?) \| (\S+) \|", j[0]["body"], re.M):
        print(f"  {row[0].strip('*'):<4}{row[1]}: {row[2]} (at least {row[3]}), since {row[4]}")


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--days", type=int, default=7)
    ap.add_argument("--list", action="store_true")
    a = ap.parse_args()
    checklist(a.days, a.list)
    issues()
    tests()
    health()


if __name__ == "__main__":
    sys.exit(main())
