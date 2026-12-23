"""lanecloud.py: lane.py's commands for work that moves between the Mac and cloud sessions, which share nothing with it but the branches on origin:
fetch takes a session's cloud/<name> in as a lane, publish gives a session a lane to start on, restack moves a lane after the one under it changed.
A branch on origin is never forced or deleted: each publish that differs from the last has a name of its own."""
import re, subprocess
from collections import Counter

import lane
from lane import REPORT, ancestor, git, must, run, stop


def subjects(commits):
    return "\n".join("  " + git("log", "-1", "--format=%h %s", c) for c in commits)


def theirs(start, tip):
    """theirs returns the commits after start up to tip, oldest first, without the reports, which never land, and those that change nothing, which no pick takes."""
    if merges := must("rev-list", "--merges", f"{start}..{tip}"):
        stop(f"the cloud branch holds a merge, which ship and batch refuse: {merges[:9]}")
    reports = must("log", "--format=%H", f"{start}..{tip}", "--", REPORT).split()
    if mixed := [c for c in reports if lane.files_of([c]) != {REPORT}]:
        stop(f"{mixed[0][:9]} changes {REPORT} beside other files, and the report never lands: have the session split it, on a branch of a new name")
    return [c for c in must("rev-list", "--reverse", f"{start}..{tip}").split() if c not in reports and lane.files_of([c])]


def under(branch, tip, lanes):
    """under returns what the cloud branch was started on: the lane or gate, as restack names it, and the commit; main's when it is neither."""
    refs = [l.split() for l in must("for-each-ref", f"--merged={tip}", "--no-merged=origin/main", "--format=%(objectname) %(refname:lstrip=3)",
                                    "refs/remotes/origin/gate", "refs/remotes/origin/cloud").splitlines()]
    for l in lanes.values():  # another session's branch may have gone on since this one left it
        f = l.get("fetched")
        part = git("merge-base", tip, f["at"]) if f and l.get("cloud") != branch else ""
        if part and part != f["from"] and ancestor(f["from"], part) and not lane.on_main(part):
            refs.append([part, l["cloud"]])
    refs = [(int(must("rev-list", "--count", f"origin/main..{sha}")), ref.startswith("cloud/base-"), ref, sha) for sha, ref in refs if ref != branch]
    if not refs:
        return "main", must("merge-base", "origin/main", tip)
    _, _, ref, sha = max(refs)
    if ref.startswith("gate/"):
        return ref, sha
    name = next((n for n, l in lanes.items() if ref in l.get("published", []) or ref == l.get("cloud") and l.get("fetched")
                 or lane.made_on(l["branch"], sha)), None)
    if not name:
        stop(f"{branch} stands on {ref}, which holds no commit of a lane here: lane.py fetch {ref}")
    while lane.files_of([sha]) == {REPORT}:
        sha = must("rev-parse", f"{sha}^")
    return name, sha


def fetch(branch):
    lanes = lane.read()["lanes"]
    name = next((n for n, l in lanes.items() if l.get("cloud") == branch), branch.removeprefix("cloud/"))
    l = lanes.get(name, {})
    local, had = l.get("branch", name), l.get("fetched")
    if l.get("cloud", branch) != branch:
        stop(f"lane {name} is of {l['cloud']}")
    here = git("rev-parse", "-q", "--verify", f"refs/heads/{local}")
    if here and not had:
        stop(f"there is a branch {local} here that did not come from {branch}: rename or remove it first")
    lane.fetch()
    tip = lane.pushed(branch) or stop(f"origin has no {branch}: its session has not pushed yet")
    if had and not ancestor(had["at"], tip):
        stop(f"{branch} was rewritten since it was fetched at {had['at'][:9]}, which its brief forbids: "
             f"push {tip[:9]} under a new name (git push origin {tip}:refs/heads/{branch}-2) and fetch that")
    on, start = (None, had["from"]) if had else under(branch, tip, lanes)
    all_ = theirs(start, tip)
    new = theirs(had["at"], tip) if had else all_
    if not all_:
        stop(f"{branch} has no commit of its own yet")
    if had:
        if not here:
            stop(f"branch {local} is gone: lane.py set {name} stage=stopped, or git branch {local} <its last commit>")
        cloud, own = lane.patch_ids(all_), lane.patch_ids(must("rev-list", "--reverse", f"origin/main..{here}").split())
        # One picked by hand is here already. The like of one fetched before is not, as when a revert is taken back: so count them.
        spare = Counter(own.values()) - Counter(cloud.get(c) for c in all_ if c not in new)
        picked = set()
        for c in new:
            if spare[cloud.get(c)]:
                spare[cloud[c]] -= 1
                picked.add(c)
        new = [c for c in new if c not in picked]
        # What a rebase put under the lane is not its own: that starts at the first commit of the cloud's.
        mine = list(own)
        first = next((i for i, c in enumerate(mine) if own[c] in cloud.values()), 0)
        added = [c for c in mine[first:] if own[c] not in cloud.values()]
        if new and l["stage"] not in lane.WORKED:
            stop(f"{name} is {l['stage']}, and {branch} has new commits:\n{subjects(new)}\nTake them in a lane after it, or set its stage first")
        if new and added:
            stop(f"both sides added commits. New on {branch}:\n{subjects(new)}\nHere on {local}:\n{subjects(added)}\nCherry-pick the cloud's by hand and "
                 f"fetch again, or lane.py publish {name} and start the next session there, on a branch of a new name")
    path = lane.worktrees().get(local)
    if new or not had:
        if not path:
            path = f"{lane.MAIN}/.claude/worktrees/{name}"
            must("worktree", "add", "-q", *([path, local] if here else ["-b", local, path, start]))
        elif dirty := must("status", "--porcelain", cwd=path):
            stop(f"{path} has uncommitted or untracked files: commit or remove them\n{dirty}")
        before = must("rev-parse", "HEAD", cwd=path)
        # A pick with --ff keeps the cloud's own commit where nothing is between, and leaves the reflog's word that this branch made it.
        rc, out = run("git", "cherry-pick", "--ff", *new, cwd=path, timeout=600)
        if rc:
            run("git", "cherry-pick", "--abort", cwd=path)
            must("reset", "-q", "--hard", before, cwd=path)
            if not here:
                run("git", "worktree", "remove", path)
                run("git", "branch", "-D", local)
            stop(f"the new commits of {branch} do not go on {local}, which is as it was:\n{subjects(new)}\n{out}")
    said = must("log", "-1", "--diff-filter=AM", "--format=%H", f"{start}..{tip}", "--", REPORT)
    done = said == tip
    report = branch.replace("/", "-") + ".md"
    pairs = {"branch": local, "cloud": branch, "fetched": {"at": tip, "from": start}, "reported": done}
    if on and on != "main":
        pairs["on"] = {"name": on, "at": start}
    if said:
        with open(f"{lane.STATE}/{report}", "w") as f:
            f.write(must("show", f"{said}:{REPORT}") + "\n")
    if new or not had:
        pairs |= {"stage": "review" if done else l["stage"] if l.get("stage") in ("building", "fixing") else "building",
                  "next": f"read {report}, then review" if done else "its cloud session works"}
    elif done and tip != had["at"] and l["stage"] in ("building", "fixing"):
        pairs |= {"stage": "review", "next": f"read {report}, then review"}
    lane.change(name, pairs)
    print(f"lane: {name} is at {git('rev-parse', '--short=9', local, '--')}" + (f", new from {branch}:\n{subjects(new)}" if new else
          f": {branch} has nothing new") + (f"\nlane: it stands on {on} at {start[:9]}" if on else ""))
    after = f", commits after it: {must('rev-list', '--count', f'{said}..{tip}')}" if said and not done else ""
    print((f"lane: its report is {lane.STATE}/{report}{after}" if said else "lane: no report yet") + ("" if done else "; its session is not done, so fetch again later"))


def publish(name):
    l = lane.read()["lanes"].get(name) or stop(f"no lane {name}")
    lane.need_hosts()
    tip = git("rev-parse", "-q", "--verify", f"refs/heads/{l['branch']}") or stop(f"no branch {l['branch']}")
    lane.fetch()
    if ancestor(tip, "origin/main"):
        stop(f"main holds all of {name}: start the session on main")
    there = {ref.split("refs/heads/")[1]: sha for sha, ref in (r.split() for r in must("ls-remote", "origin", "refs/heads/cloud/*").splitlines())}
    to = next((n for n in l.get("published", []) if there.get(n) == tip), None)
    if to:
        print(f"lane: {to} holds {tip[:9]} already")
    else:
        if subprocess.run([f"{lane.DEV}/../private-check.sh", "", tip], cwd=lane.MAIN, stdin=subprocess.DEVNULL).returncode:
            stop("the private check failed, see above: nothing was pushed")
        to = next(n for n in [f"cloud/base-{name}"] + [f"cloud/base-{name}-{i}" for i in range(2, 1000)] if n not in there)
        must("push", "-q", "origin", f"{tip}:refs/heads/{to}", timeout=300)
        must("update-ref", f"refs/remotes/origin/{to}", tip)
        lane.change(name, {"published": l.get("published", []) + [to]})
        print(f"lane: pushed {to} at {tip[:9]}")
    print(f"lane: its brief starts with: git fetch origin {to} && git switch -c cloud/<name> {tip}")


def restack(name, to):
    lanes = lane.read()["lanes"]
    l = lanes.get(name) or stop(f"no lane {name}")
    to = to or l.get("on", {}).get("name") or stop(f"the table does not say what {name} stands on: lane.py restack {name} LANE, gate/NAME or main")
    if to == name or to not in lanes and to != "main" and not to.startswith("gate/"):
        stop(f"no lane {to}")
    if l["stage"] not in lane.WORKED:
        stop(f"{name} is {l['stage']}")
    path = lane.worktrees().get(l["branch"]) or stop(f"branch {l['branch']} is not checked out in any worktree, or a rebase there is not done")
    if dirty := must("status", "--porcelain", cwd=path):
        stop(f"{path} has uncommitted or untracked files: commit or remove them\n{dirty}")
    lane.fetch()
    ref = f"refs/heads/{lanes[to]['branch']}" if to in lanes else f"refs/remotes/origin/{to}"
    target, tip = git("rev-parse", "-q", "--verify", ref) or stop(f"there is no {ref}"), must("rev-parse", "HEAD", cwd=path)
    stands = lane.stands(l)
    # Without a record, the reflog of what it stands on knows the commit it left from, also after a rebase.
    at = stands["at"] if stands else git("merge-base", "--fork-point", ref, tip) or must("merge-base", ref, tip)
    record = {"on": {"name": to, "at": target} if to != "main" else None}
    if ancestor(target, tip) and ancestor(at, target):
        lane.change(name, record)
        return print(f"lane: {name} stands on {to} at {target[:9]}: nothing to move")
    rc, out = run("git", "rebase", "-q", "--onto", target, at, cwd=path, timeout=600)
    if rc:
        run("git", "rebase", "--abort", cwd=path)
        stop(f"{name} does not go onto {to} by itself, and is as it was. By hand: cd {path} && git rebase --onto {target[:9]} {at[:9]}\n"
             f"then lane.py restack {name} {to} again, which records it\n{out}")
    now = must("rev-parse", "HEAD", cwd=path)
    odd = lane.same(tip, now, target, at)
    ready = l.get("ready")
    if ready and ready["commit"] == tip and not odd:
        record["ready"] = ready | {"commit": now}
    lane.change(name, record)
    print(f"lane: {name} moved from {at[:9]} to {to} at {target[:9]}, and is at {now[:9]}:\n{subjects(must('rev-list', '--reverse', f'{target}..{now}').split())}")
    print(f"lane: the move changed what a review of {tip[:9]} read, have it read again:\n{odd}" if odd else
          f"lane: its own commits are unchanged, so a review of {tip[:9]} holds for {now[:9]}")


def main(a):
    if a[0] == "fetch" and len(a) == 2 and re.fullmatch(r"cloud/(?!base-)[A-Za-z0-9._-]+", a[1]):
        fetch(a[1])
    elif a[0] == "publish" and len(a) == 2:
        publish(a[1])
    elif a[0] == "restack" and len(a) in (2, 3):
        restack(a[1], (a[2:] or [None])[0])
    else:
        raise SystemExit(lane.__doc__)
