#!/usr/bin/env python3
"""waits.py [FROM [TO]]: the numbers of a workflow check (workflow-check.md) between two local times (YYYY-MM-DDTHH:MM; by default since the last
line of workflow-check.tsv, else 3 days ago): boxrun's waits, what each machine ran and how long it stood idle while a run that fit it waited,
gates and hosted hours, the time from a commit's author date to main and from a cloud session's report to the next commit on its work, tokens; each beside the last check's; then the gates that failed, each once, and
the watchdog's other findings that came more than twice. It reads what the tools keep in the state folder and the agents' transcripts, and asks nobody.
Idle is an upper bound where a GitHub job, the soak or, before runs/answers.tsv began, a lent machine's absence held the room; the VM
rs-test, up only while somebody needs it, counts from the first pass of the watchdog that found it running."""
import bisect, datetime, glob, json, os, re, subprocess, sys, time
from collections import Counter, defaultdict

from machines import machines
from opscheck import rows

ENV = dict(l.split("=", 1) for l in subprocess.run([os.path.join(os.path.dirname(os.path.abspath(__file__)), "env.sh")],
                                                   capture_output=True, text=True, check=True).stdout.splitlines())
H = ENV["state"]
REPORT = "CLOUD-REPORT.md"
PATIENT = 300  # a run that waited less is not held against a machine


def at(s):
    return datetime.datetime.fromisoformat(s).timestamp()


def last_check():
    last = rows(f"{H}/workflow-check.tsv")
    return at(last[-1][0]) if last else None


def pct(v, p):
    v = sorted(v)
    return v[min(len(v) - 1, int(len(v) * p))] if v else 0


def boxruns(a, b, out, say):
    runs = [(float(r[0]), float(r[1]), r[3], float(r[4]), float(r[5]), r[6], r[7]) for r in rows(f"{H}/runs/run-queue.tsv")
            if len(r) > 7 and r[0].isdigit() and r[1].isdigit()]
    mine = [r for r in runs if a <= r[1] < b]
    w = [(r[1] - r[0]) / 60 for r in mine]
    out.update(runs=len(w), wait_med_m=round(pct(w, .5)), wait_p90_m=round(pct(w, .9)))
    say(f"boxrun: {len(w)} runs started; waited min median {pct(w, .5):.0f}, p90 {pct(w, .9):.0f}, max {max(w, default=0):.0f}")
    # A run's end is in the other table: the same runner, worktree and command, begun within 3 s.
    began, passed, hours, ended = defaultdict(list), Counter(), Counter(), Counter()
    for r in rows(f"{H}/runs/boxrun-results.tsv"):
        if len(r) > 6 and r[0].isdigit() and r[6].isdigit():
            began[r[2], r[3], r[4]].append((float(r[0]) - float(r[6]), float(r[0])))
            if a <= float(r[0]) < b:
                ended[r[2]] += 1
                passed[r[2]] += r[5] == "pass"
                hours[r[2]] += float(r[6]) / 3600
    n = int((b - a) // 60)
    minutes = lambda x, y: range(max(0, int((x - a) // 60)), min(n, int((y - a) // 60)))
    used, waiting = defaultdict(lambda: [[0, 0] for _ in range(n)]), [[] for _ in range(n)]
    for asked, started, on, cpu, gb, tree, cmd in runs:
        for i in minutes(asked + PATIENT, started):
            waiting[i].append((cpu, gb))
        end = next((e for s, e in began[on, tree, cmd] if abs(s - started) <= 3), started)
        for i in minutes(started, end):
            used[on][i][0] += cpu
            used[on][i][1] += gb
    away = defaultdict(list)
    for r in rows(f"{H}/runs/answers.tsv"):
        away[r[1]].append((float(r[0]), r[2] == "1"))
    for m in machines(ENV).values():
        if m.reach == "self":
            continue
        seen, idle, use = away[m.name], 0, used[m.name]
        for i in range(n):
            k = bisect.bisect(seen, (a + 60 * i, True))
            if not (seen[k - 1][1] if k else m.name != "rs-test"):
                continue
            cpu, gb = m.cpu - use[i][0], m.gb - use[i][1] - 12 * (m.name == "rs-ci")  # boxrun.sh's caps
            idle += any(c <= cpu and g <= gb for c, g in waiting[i])
        out[f"idle_{m.name}_h"] = round(idle / 60, 1)
        say(f"  {m.name}: {ended[m.name]} runs, {passed[m.name]} passed, {hours[m.name]:.1f} h; idle {idle / 60:.1f} h while a run that fits waited 5+ min")
    for on in ("hosted", "local"):
        say(f"  {on}: {ended[on]} runs, {passed[on]} passed, {hours[on]:.1f} h")
    out["hosted_share"] = round(sum(r[2] == "hosted" for r in mine) / max(1, len(mine)), 2)


def gates(a, b, out, say):
    with open(f"{H}/runs/pipeline-health.tsv") as f:
        lines = [l.rstrip("\n").split("\t") for l in f if not l.startswith("#")]
    got = [r for r in (dict(zip(lines[0], l)) for l in lines[1:]) if a < at(r["end"]) <= b]
    total = lambda c: sum(float(r.get(c) or 0) for r in got)
    med = lambda c: pct([float(r[c]) for r in got if r.get(c)], .5)
    out.update(gates=round(total("gates_pushed")), gates_landed=round(total("gates_landed")), gates_failed=round(total("gates_failed")),
               landable_med_m=round(med("landable_med_m")), gate_hosted_h=round(total("hosted_h_gate")), gate_failed_h=round(total("hosted_h_gate_failed")),
               try_hosted_h=round(total("hosted_h_try")), agent_q_h=round(total("agent_q_h")))
    say(f"gates (health.py, {len(got)} windows): {out['gates']} pushed, {out['gates_landed']} landed, {out['gates_failed']} failed; push to landable median "
        f"{out['landable_med_m']} min; hosted h: gates {out['gate_hosted_h']}, of them failed or cancelled {out['gate_failed_h']}, try {out['try_hosted_h']}; "
        f"agents' queue {out['agent_q_h']} h")


def git(*a):
    return subprocess.run(["git", "-C", ENV["main"], *a], capture_output=True, text=True, check=True).stdout


def landings(a, b, out, say):
    """landings measures each commit main got, from the date its author first wrote it, which a rebase keeps, by the entries origin/main's reflog has here."""
    main = [l.split() for l in git("reflog", "show", "--format=%H %gd", "--date=unix", "refs/remotes/origin/main").splitlines()]
    took = []
    for (new, when), (old, _) in zip(main, main[1:]):
        t = int(re.search(r"{(\d+)}", when)[1])
        if a <= t < b:
            took += [(t - int(at)) / 3600 for at in git("log", "--no-merges", "--format=%at", f"{old}..{new}").split()]
    out.update(author_landed_med_h=round(pct(took, .5), 1), author_landed_p90_h=round(pct(took, .9), 1))
    say(f"landings: a commit's author date to main median {pct(took, .5):.1f} h, p90 {pct(took, .9):.1f} h of {len(took)}")


def lanes(a, b, out, say):
    shipped, gate, ships = {}, [], []
    with open(f"{H}/runs/lanes.log") as f:
        for l in f:
            m = re.match(r"(\S+) ([\w.-]+): (.*)", l)
            if not m:
                continue
            t, n, text = at(m[1]), m[2], m[3]
            if text.startswith("shipped "):
                shipped[n] = t
                ships += [", unchecked: " in text] if a <= t < b else []
            elif re.fullmatch(r"gate/\S+ landed", text):
                if a <= t < b:
                    gate += [(t - shipped[n]) / 3600] if n in shipped else []
                shipped.pop(n, None)
    out.update(shipped_landed_med_h=round(pct(gate, .5), 1), ships=len(ships), unchecked=sum(ships))
    say(f"lanes: shipped to landed median {pct(gate, .5):.1f} h of {len(gate)}; {sum(ships)} of {len(ships)} ships went --unchecked")


def cloud(a, b, out, say):
    """cloud measures how long the work of a cloud session lay after its final report: until the first commit that builds on its last one, or is a copy
    of it, which has its author date. A report over no commit of its own, a review's, has nothing to build on."""
    commits = {}  # {commit: (committed, authored, parents)}
    for l in git("log", "--all", f"--since={int(a) - 7 * 86400}", "--format=%H|%ct|%at|%P").splitlines():
        c, ct, when, parents = l.split("|")
        commits[c] = int(ct), when, parents.split()
    told = git("log", "--remotes=origin/cloud", f"--since={int(a) - 7 * 86400}", "--diff-filter=AM", "--format=%H", "--", REPORT).split()
    main = set(git("rev-list", f"--since={int(a) - 7 * 86400}", "origin/main").split())
    took, none = [], 0
    for c in told:
        if not a <= commits[c][0] < b or git("show", f"{c}:{REPORT}").startswith("RUNNING"):
            continue
        work = c
        while work in told:
            work = (commits[work][2] or [""])[0]
        if work not in commits or work in main:
            continue
        after = [ct for x, (ct, when, parents) in commits.items() if commits[c][0] < ct < b and x not in told and (when == commits[work][1] or {c, work} & {*parents})]
        took += [(min(after) - commits[c][0]) / 3600] if after else []
        none += not after
    out.update(report_next_med_h=round(pct(took, .5), 1), report_next_p90_h=round(pct(took, .9), 1), reports_left=none)
    say(f"cloud: a report to the next commit on its work median {pct(took, .5):.1f} h, p90 {pct(took, .9):.1f} h of {len(took)}; {none} more have none yet")


def tokens(a, b, out, say):
    """tokens counts each answer once: a transcript repeats its usage on every line of it."""
    got, files = {}, 0
    top = os.path.dirname(H)
    for p in glob.glob(f"{top}*/*.jsonl") + glob.glob(f"{top}*/*/subagents/**/*.jsonl", recursive=True):
        if os.path.getmtime(p) < a:
            continue
        with open(p, errors="replace") as f:
            before = len(got)
            for l in f:
                if '"usage"' not in l:
                    continue
                try:
                    d = json.loads(l)
                    if a <= at(d["timestamp"].replace("Z", "+00:00")) < b:
                        got[d["message"]["id"]] = d["message"]["usage"]
                except (ValueError, KeyError, TypeError):
                    pass
            files += len(got) > before
    n = lambda k: sum(u.get(k) or 0 for u in got.values()) / 1e6
    out.update(sessions=files, out_mtok=round(n("output_tokens"), 1), written_mtok=round(n("cache_creation_input_tokens")), read_mtok=round(n("cache_read_input_tokens")))
    say(f"tokens: {files} sessions and agents, {len(got)} answers; M tokens written out {out['out_mtok']}, to the cache {out['written_mtok']}, read from it {out['read_mtok']}")


def numbers(a, b):
    """numbers returns {name: number} and the lines that say them."""
    out, lines = {}, []
    for part in boxruns, gates, landings, lanes, cloud, tokens:
        try:
            part(a, b, out, lines.append)
        except (OSError, IndexError, subprocess.CalledProcessError) as e:
            lines.append(f"{part.__name__}: not read: {e}")
    return out, lines


def main():
    b = at(sys.argv[2]) if len(sys.argv) > 2 else time.time()
    a = at(sys.argv[1]) if len(sys.argv) > 1 else last_check() or b - 3 * 86400
    out, lines = numbers(a, b)
    print(f"{time.strftime('%m-%d %H:%M', time.localtime(a))} to {time.strftime('%m-%d %H:%M', time.localtime(b))}, {(b - a) / 86400:.1f} days")
    print("\n".join(lines))
    past = rows(f"{H}/workflow-check.tsv")
    was = dict(p.split("=") for p in past[-1][2].split()) if past else {}
    print("now (the check of " + (past[-1][0] if past else "none yet") + "): " + " ".join(f"{k}={v}" + (f"({was[k]})" if k in was else "") for k, v in out.items()))
    told = [r for r in rows(f"{H}/findings.tsv") if len(r) > 3 and a <= at(r[0]) < b and not r[3].startswith(("cleared after ", "still, since "))]
    failed = {}  # {gate: its findings}: a batch's has one for each member
    for r in told:
        if r[1] == "gates" and " FAILED " in r[3]:
            failed.setdefault(r[3].split()[0], []).append(r)
    for f in failed.values():
        print(f"failed gate: {f[0][0][5:16]} {', '.join(dict.fromkeys(r[2] for r in f))}: {f[0][3][:80]}")
    for (case, who), n in Counter((r[1], r[2]) for r in told if not (r[1] == "gates" and " FAILED " in r[3])).most_common():
        if n > 2:
            print(f"found {n} times: {case}, {who}: {next(r[3] for r in reversed(told) if (r[1], r[2]) == (case, who))[:120]}")


if __name__ == "__main__":
    main()
