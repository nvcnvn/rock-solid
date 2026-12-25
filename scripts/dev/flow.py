#!/usr/bin/env python3
"""flow.py [--days 1 7]: how well work flows to main, a column a window: DORA's four keys and what explains them.
flow.py sql [QUERY]: asks runs/flow.duckdb, which each report fills again; with no QUERY, its tables.
flow.py note conflict|seeds|falsealarm|redone MINUTES TEXT: notes work no log shows: a conflict of meaning, one of planted-bug seeds alone, a
failed check whose product was fine, work done again since a commit below it changed.

Tables: commit (landed: the push that brought it to main), fix (a commit and an issue it fixes), cause (a fix and the commit that brought
its bug, which the fix names in a line "Introduced-by: COMMIT"), issue, stage (a lane's time in each), gate, note, hosted (GitHub's runners every 5 to 10 minutes), wait (a boxrun's for its
runner), book (the Mac's ledger), token (a model's reply: fresh and cached input, output). View spend: token
by stage; a session at work on its lane during its review is fixing. The Mac's sessions are counted from their transcripts, a cloud one from
the line "Tokens: session=ID fresh=N cached=N out=N" of its CLOUD-REPORT.md, the largest a session wrote. View bug: issues labelled
product, data-loss or common-fault but for duplicates and those not reproduced, with the cause named. No cause is guessed: the commit that
last wrote the lines a fix takes out was the right one for 1 of the 16 fixes whose messages say it. Needs duckdb, gh and the Mac's logs.
"""
import argparse, concurrent.futures as cf, glob, json, os, re, subprocess, sys, tempfile, time
from datetime import datetime

from machines import refuse_on_cloud

ENV = dict(l.split("=", 1) for l in subprocess.run([os.path.join(os.path.dirname(os.path.abspath(__file__)), "env.sh")],
                                                   capture_output=True, text=True, check=True).stdout.splitlines())
RUNS, REPO, MAIN = ENV["state"] + "/runs", ENV["repo"], ENV["main"]
DB, NOTES = RUNS + "/flow.duckdb", RUNS + "/flow-notes.tsv"
HOSTED = int(open(os.path.join(os.path.dirname(os.path.abspath(__file__)), "hosted-jobs")).read())
CPUS = 13  # what the Mac's ledger gives out
KINDS = ("conflict", "seeds", "falsealarm", "redone")

TABLES = {
    "commit": "sha TEXT, written TIMESTAMP, landed TIMESTAMP, push TEXT, subject TEXT",
    "fix": "sha TEXT, issue INT",
    "cause": "fix TEXT, cause TEXT",
    "issue": "number INT, opened TIMESTAMP, closed TIMESTAMP, title TEXT, labels TEXT[]",
    "stage": "lane TEXT, place TEXT, stage TEXT, began TIMESTAMP, ended TIMESTAMP",
    "gate": "branch TEXT, conclusion TEXT, began TIMESTAMP, ended TIMESTAMP",
    "token": "used TIMESTAMP, lane TEXT, kind TEXT, model TEXT, fresh BIGINT, cached BIGINT, out BIGINT",
    "hosted": "seen TIMESTAMP, running INT, queued INT",
    "wait": "asked TIMESTAMP, runner TEXT, seconds INT",
    "book": "began TIMESTAMP, ended TIMESTAMP, cpu DOUBLE, filler BOOL",
    "note": "noted TIMESTAMP, kind TEXT, minutes INT, text TEXT",
}
VIEWS = """
CREATE OR REPLACE VIEW lane AS SELECT lane, any_value(place) AS place, min(began) AS began, arg_min(stage, began) = 'building' AS whole,
    min(began) FILTER (stage = 'landed') AS landed, arg_max(stage, began) AS now
  FROM stage WHERE NOT regexp_matches(lane, '^((batch|stack)-?[0-9]|b[0-9]{4})') GROUP BY lane;  -- a batch carries other lanes' work
CREATE OR REPLACE VIEW spend AS
  SELECT t.*, CASE WHEN kind <> 'work' THEN kind WHEN s.stage = 'review' THEN 'fixing' WHEN s.stage IN ('building', 'fixing', 'gate') THEN s.stage
    WHEN t.used < (SELECT min(began) FROM stage b WHERE b.lane = t.lane) THEN 'building' ELSE 'other' END AS stage
  FROM token t LEFT JOIN stage s ON s.lane = t.lane AND t.used >= s.began AND t.used < s.ended;
CREATE OR REPLACE VIEW bug AS
  SELECT i.*, list_contains(labels, 'data-loss') AS loss, c.sha AS cause, c.landed AS caused
  FROM issue i LEFT JOIN (
    SELECT f.issue, k.cause FROM fix f JOIN cause k ON k.fix = f.sha JOIN commit c ON c.sha = k.cause JOIN issue i ON i.number = f.issue
    WHERE c.landed < i.opened QUALIFY row_number() OVER (PARTITION BY f.issue ORDER BY c.landed DESC) = 1
  ) k ON k.issue = i.number LEFT JOIN commit c ON c.sha = k.cause
  WHERE list_has_any(labels, ['product', 'data-loss', 'common-fault']) AND NOT list_has_any(labels, ['duplicate', 'not-reproduced', 'invalid', 'wontfix']);
"""
SPREAD = "coalesce(format('{:.1f} h, 9 in 10 under {:.0f} h ({})', median(h), quantile_cont(h, 0.9), count(h)), 'none')"
HOURS = "date_diff('second', {}, {}) / 3600.0 AS h"
IN = "BETWEEN getvariable('since') AND getvariable('until')"


def spread(a, b, rest):
    return f"SELECT {SPREAD} FROM (SELECT {HOURS.format(a, b)} FROM {rest})"


REPORT = [
    ("LEAD TIME  start to main, a lane", spread("began", "landed", f"lane WHERE whole AND landed {IN}")),
    *((f"           the same, {n}", spread("began", "landed", f"lane WHERE place = '{p}' AND whole AND landed {IN}"))
      for p, n in (("mac", "on the Mac from start to end"), ("cloud", "in the cloud from the start"), ("moved", "moved to the cloud"))),
    ("           written to main, a commit", spread("written", "landed", f"commit WHERE landed {IN}")),
    *((f"           hours in {s}, a landed lane", f"SELECT {SPREAD} FROM (SELECT sum(date_diff('second', s.began, s.ended)) / 3600.0 AS h FROM stage s "
       f"JOIN lane l USING (lane) WHERE l.landed {IN} AND s.stage = '{s}' AND s.ended <= l.landed GROUP BY lane)") for s in ("building", "review", "fixing", "stopped")),
    *((f"TOKENS     {n}: out / new in / re-read, M", f"SELECT format('{{:.1f}} / {{:.1f}} / {{:.0f}}', coalesce(sum(out), 0) / 1e6, coalesce(sum(fresh), 0) / 1e6, coalesce(sum(cached), 0) / 1e6) FROM spend WHERE stage = '{s}' AND used {IN}")
      for s, n in (*((s, s) for s in ("building", "review", "fixing", "gate", "coordinating")), ("other", "in no logged lane"))),
    ("           landed lanes with a count", f"SELECT format('{{}} of {{}}', count(*) FILTER (lane IN (SELECT lane FROM token)), count(*)) FROM lane WHERE landed {IN}"),
    ("LANDINGS   a day / commits each", f"SELECT format('{{:.1f}} / {{:.0f}}', count(DISTINCT push) / getvariable('days'), count(*) / greatest(count(DISTINCT push), 1)) FROM commit WHERE landed {IN}"),
    ("FAILURES   landed commits named as a bug's cause", f"SELECT format('{{}} of {{}}', count(*) FILTER (sha IN (SELECT cause FROM bug)), count(*)) FROM commit WHERE landed {IN}"),
    ("           bugs closed that name their cause", f"SELECT format('{{}} of {{}}', count(cause), count(*)) FROM bug WHERE closed {IN}"),
    ("           landed to found, of bugs found", spread("caused", "opened", f"bug WHERE caused IS NOT NULL AND opened {IN}")),
    ("BUGS       found / data loss / closed", f"SELECT format('{{}} / {{}} / {{}}', count(*) FILTER (opened {IN}), count(*) FILTER (loss AND opened {IN}), count(*) FILTER (closed {IN})) FROM bug"),
    ("           open at the end / data loss", "SELECT format('{} / {}', count(*), count(*) FILTER (loss)) FROM bug WHERE opened <= getvariable('until') AND (closed IS NULL OR closed > getvariable('until'))"),
    ("           found to fixed", spread("opened", "closed", f"bug WHERE closed {IN}")),
    ("           the same, data loss", spread("opened", "closed", f"bug WHERE loss AND closed {IN}")),
    ("GATE       passed / runs", f"SELECT format('{{}} / {{}} ({{:.0f}}%)', count(*) FILTER (conclusion = 'success'), count(*), 100.0 * count(*) FILTER (conclusion = 'success') / greatest(count(*), 1)) FROM gate WHERE began {IN}"),
    ("           hours in runs that did not pass", f"SELECT format('{{:.1f}}', coalesce(sum(date_diff('second', began, ended)) / 3600.0, 0)) FROM gate WHERE conclusion <> 'success' AND began {IN}"),
    ("MACHINES   GitHub's jobs in use / time with some queued", f"SELECT coalesce(format('{{:.0f}}% / {{:.0f}}%', 100 * avg(used), 100 * avg(queue)), 'none') FROM (SELECT avg(least(running, {HOSTED}) / {HOSTED}.0) AS used, avg((queued > 0)::INT) AS queue FROM hosted WHERE seen {IN} GROUP BY date_trunc('hour', seen))"),
    ("           the Mac's cpu booked / by idle filler", f"SELECT format('{{:.0f}}% / {{:.0f}}%', coalesce(sum(c), 0), coalesce(sum(c) FILTER (filler), 0)) FROM (SELECT filler, 100 * cpu * date_diff('second', greatest(began, getvariable('since')), least(ended, getvariable('until'))) / ({CPUS} * 86400.0 * getvariable('days')) AS c FROM book WHERE began < getvariable('until') AND ended > getvariable('since'))"),
    ("           the Mac's runs' wait for a machine / in all", f"SELECT coalesce(format('{{:.0f}} min, 9 in 10 under {{:.0f}} / {{:.0f}} h', median(seconds) / 60, quantile_cont(seconds, 0.9) / 60, sum(seconds) / 3600), 'none') FROM wait WHERE asked {IN}"),
    ("NOTED      times / minutes, a kind", f"SELECT coalesce(string_agg(format('{{}} {{}}/{{}}', kind, n, m), ', ' ORDER BY kind), 'none') FROM (SELECT kind, count(*) AS n, sum(minutes) AS m FROM note WHERE noted {IN} GROUP BY kind)"),
]


def run(*a, **k):
    return subprocess.run(a, capture_output=True, text=True, check=True, errors="replace", cwd=MAIN, **k).stdout


def sql(text, *flags):
    r = subprocess.run(["duckdb", "-no-agent", "-no-init", "-bail", *flags, DB], input=text, capture_output=True, text=True)
    if r.returncode:
        sys.exit(f"flow: {r.stderr.strip()}")
    return r.stdout


def at(s):
    return datetime.fromisoformat(re.sub(r"([+-]\d\d)(\d\d)$", r"\1:\2", s.replace("Z", "+00:00"))).timestamp()


def stages(lines, now):
    """stages returns a row for each stage each lane was in, reviews' lanes left out: nothing after its landing."""
    rows, last = [], {}
    for l in lines:
        m = re.match(r"(\S+) ([\w.-]+): (.*)", l)
        if not m or m[2].startswith("review-"):
            continue
        new = re.search(r"\bstage=(\w+)", m[3])
        new = new[1] if new else "landed" if re.search(r"^gate/\S+ landed$", m[3]) else None
        old = last.get(m[2])
        if not new or old and old["stage"] in ("landed", new):
            continue
        t = at(m[1])
        if old:
            old["ended"] = t
        last[m[2]] = {"lane": m[2], "stage": new, "began": t, "ended": now}
        rows.append(last[m[2]])
    return rows


def replies(path):
    """replies returns each of a transcript's model replies once: when, by which model, and its fresh input, cached input and output tokens."""
    got = {}
    for l in open(path, errors="replace"):
        if '"usage"' not in l:
            continue
        try:
            d = json.loads(l)
        except ValueError:
            continue
        m = d.get("message") or {}
        if d.get("type") == "assistant" and (u := m.get("usage")) and m.get("model") != "<synthetic>":
            got[m["id"]] = (at(d["timestamp"]), m.get("model"), u["input_tokens"] + (u.get("cache_creation_input_tokens") or 0), u.get("cache_read_input_tokens") or 0, u["output_tokens"])
    return list(got.values())


def tokens(lanes, since):
    """tokens returns a row for each reply since then, with the lane its session or sub-agent worked on."""
    home, rows, of = os.path.expanduser("~/.claude/projects/"), [], {}
    for e in glob.glob(RUNS + "/sessions/*.env"):
        d = dict(l.rstrip("\n").split("=", 1) for l in open(e) if "=" in l)
        of[d.get("transcript")] = d["lane"]
    main = home + re.sub(r"[/.]", "-", MAIN)
    paths = [p for p in {*glob.glob(main + "*/**/*.jsonl", recursive=True), *of} if p and os.path.exists(p) and os.path.getmtime(p) > since]
    with cf.ProcessPoolExecutor(4) as ex:
        for p, got in zip(paths, ex.map(replies, paths, chunksize=4)):
            lane, about, meta = of.get(p), "", p.replace(".jsonl", ".meta.json")
            if os.path.exists(meta):
                about = json.load(open(meta)).get("description", "")
                lane = max(lanes & set(re.findall(r"[\w-]+", about.lower())), key=len, default=None)
            kind = ("review" if re.search(r"^review|-(review|look)", lane or "") or re.search(r"\b(re-?)?(review|QA)", about, re.I) and not re.match(r"(fix|finish|apply)\b", about, re.I)
                    else "coordinating" if os.path.dirname(p) == main and not lane else "work")
            rows += [{"used": t, "lane": lane, "kind": kind, "model": m, "fresh": i, "cached": c, "out": o} for t, m, i, c, o in got]
    refs = run("git", "for-each-ref", "--format=%(refname)", "refs/remotes/origin/cloud").split()
    said = subprocess.run(["git", "grep", "-E", "^Tokens: session=", *refs, "--", "CLOUD-REPORT.md"], cwd=MAIN, capture_output=True, text=True).stdout
    lane_of = {b: l for l, b in re.findall(r"^\S+ ([\w.-]+): .*\bcloud=(cloud/\S+)", open(RUNS + "/lanes.log", errors="replace").read(), re.M)}
    top = {}  # a session's count so far stands on each branch it pushed
    for ref, sid, i, c, o in re.findall(r"^refs/remotes/origin/(\S+?):CLOUD-REPORT\.md:Tokens: session=(\S+) fresh=(\d+) cached=(\d+) out=(\d+)", said, re.M):
        top[sid] = max(top.get(sid, (-1,)), (int(o), int(i), int(c), ref))
    for o, i, c, ref in top.values():
        lane = lane_of.get(ref, ref.removeprefix("cloud/"))
        rows.append({"used": int(run("git", "log", "-1", "--format=%ct", f"origin/{ref}")), "lane": lane, "kind": "review" if lane.startswith("review") else "work", "fresh": i, "cached": c, "out": o})
    return rows


def load():
    now, rows = time.time(), {t: [] for t in TABLES}
    with cf.ThreadPoolExecutor(4) as ex:
        issues = ex.submit(run, "gh", "issue", "list", "-R", REPO, "--state", "all", "--limit", "1000", "--json", "number,createdAt,closedAt,stateReason,title,labels")
        gates = ex.submit(run, "gh", "run", "list", "-R", REPO, "--workflow", "gate", "--limit", "600", "--json", "headBranch,conclusion,createdAt,updatedAt")
        pushes = sorted((int(m[2]), m[1]) for m in re.finditer(r"^(\w+) \S+@\{(\d+)\}$", run("git", "reflog", "show", "origin/main", "--date=unix", "--format=%H %gd"), re.M))
        came = {c: (t, b) for (_, a), (t, b) in zip(pushes, pushes[1:]) for c in run("git", "rev-list", f"{a}..{b}").split()}
        named = {}
        for c in run("git", "log", "--format=%H%x1f%at%x1f%ct%x1f%s%x1f%b%x1e", "origin/main").split("\x1e")[:-1]:
            sha, wrote, put, subject, body = c.strip("\n").split("\x1f")
            t, push = came.get(sha, (int(put), None))
            rows["commit"].append({"sha": sha, "written": int(wrote), "landed": t, "push": push, "subject": subject})
            if fixes := {int(n) for n in re.findall(r"^Fixes #(\d+)", body, re.M)}:
                rows["fix"] += [{"sha": sha, "issue": n} for n in fixes]
                named[sha] = re.findall(r"^Introduced-by: ([0-9a-f]{7,40})", body, re.M)
        shas = [c["sha"] for c in rows["commit"]]
        for sha, causes in named.items():
            rows["cause"] += [{"fix": sha, "cause": s} for w in causes for s in shas if s.startswith(w)]
        rows["issue"] = [{"number": i["number"], "opened": at(i["createdAt"]), "closed": i["closedAt"] and at(i["closedAt"]), "title": i["title"],
                          "labels": [l["name"] for l in i["labels"]] + ["wontfix"] * (i["stateReason"] in ("NOT_PLANNED", "DUPLICATE"))} for i in json.loads(issues.result())]
        rows["gate"] = [{"branch": g["headBranch"], "conclusion": g["conclusion"], "began": at(g["createdAt"]), "ended": at(g["updatedAt"])}
                        for g in json.loads(gates.result()) if g["headBranch"].startswith("gate/") and g["conclusion"]]
    rows["stage"] = stages(open(RUNS + "/lanes.log", errors="replace"), now)
    began, clouds = {}, {}
    for r in rows["stage"]:
        began.setdefault(r["lane"], r["began"])
    for t, lane in re.findall(r"^(\S+) ([\w.-]+): .*\bcloud=cloud/", open(RUNS + "/lanes.log", errors="replace").read(), re.M):
        clouds.setdefault(lane, at(t))
    for r in rows["stage"]:
        t = clouds.get(r["lane"])
        r["place"] = "mac" if t is None else "cloud" if t <= began[r["lane"]] + 900 else "moved"
    for l in open(RUNS + "/ci-util.tsv"):
        c = l.split("\t")
        if c[0][:2] == "20" and c[1].isdigit() and c[2].isdigit():
            rows["hosted"].append({"seen": at(c[0]), "running": int(c[1]), "queued": int(c[2])})
    for l in open(RUNS + "/run-queue.tsv", errors="replace"):
        c = l.split("\t")
        if c[0].isdigit() and c[2].isdigit():
            rows["wait"].append({"asked": int(c[0]), "runner": c[3], "seconds": int(c[2])})
    for l in open(os.path.expanduser("~/.cache/claude-res/history.jsonl"), errors="replace"):
        b = json.loads(l)
        if b.get("started") and b.get("ended") and b["cpu"]:
            rows["book"].append({"began": b["started"], "ended": b["ended"], "cpu": b["cpu"], "filler": "fleet" in b["name"]})
    rows["token"] = tokens({r["lane"] for r in rows["stage"]}, now - 30 * 86400)
    if os.path.exists(NOTES):
        rows["note"] = [dict(zip(("noted", "kind", "minutes", "text"), l.rstrip("\n").split("\t"))) for l in open(NOTES)]
    with tempfile.TemporaryDirectory() as d:
        q = "SET TimeZone = 'UTC'; BEGIN;"
        for t, cols in TABLES.items():
            names = [c.split() for c in cols.split(", ")]
            with open(f"{d}/{t}", "w") as f:
                f.writelines(json.dumps(r) + "\n" for r in rows[t])
            raw = ", ".join(f"{n}: '{'DOUBLE' if k == 'TIMESTAMP' else k}'" for n, k in names)
            pick = ", ".join(f"make_timestamp(({n} * 1000000)::BIGINT) AS {n}" if k == "TIMESTAMP" else n for n, k in names)
            q += f"CREATE OR REPLACE TABLE {t} AS SELECT {pick} FROM read_json('{d}/{t}', format = 'newline_delimited', columns = {{{raw}}});\n"
        sql(q + VIEWS + "COMMIT;")


def selftest():
    h, day = 3600, "2026-12-25T{}:00:00+0700 "
    t0 = at("2026-12-25T10:00:00+07:00")
    got = stages([day.format(10) + "a: stage=building next=review", day.format(12) + "a: stage=review", day.format(13) + "a: note=once stack4 landed",
                  day.format(14) + "a: gate/a landed", day.format(15) + "a: stage=landed by_hand=True", day.format(11) + "review-b: stage=building", "another line"], t0 + 9 * h)
    want = [("building", 0, 2), ("review", 2, 4), ("landed", 4, 9)]
    assert [(r["stage"], (r["began"] - t0) / h, (r["ended"] - t0) / h) for r in got] == want, got


def main():
    cmd, rest = (sys.argv[1:2] or [""])[0], sys.argv[2:]
    if cmd == "--selftest":
        return selftest()
    refuse_on_cloud(ENV)
    if cmd == "sql":
        return print(sql(" ".join(rest) or "SELECT table_name, list(column_name) AS columns FROM information_schema.columns GROUP BY 1 ORDER BY 1", "-box"), end="")
    if cmd == "note":
        if len(rest) < 3 or rest[0] not in KINDS or not rest[1].isdigit():
            sys.exit(__doc__)
        with open(NOTES, "a") as f:
            f.write(f"{int(time.time())}\t{rest[0]}\t{rest[1]}\t{' '.join(rest[2:])}\n")
        return
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("--days", type=float, nargs="+", default=[1, 7], help="windows that end now")
    p.add_argument("--before", type=float, default=0, help="end the windows this many days ago")
    a = p.parse_args()
    load()
    q = "".join(f"SET VARIABLE days = {d}; SET VARIABLE until = now()::TIMESTAMP - INTERVAL '{a.before * 24:g} hours'; SET VARIABLE since = getvariable('until') - INTERVAL '{d * 24:g} hours';\n"
                + "".join(s + ";\n" for _, s in REPORT) for d in a.days)
    got = sql("SET TimeZone = 'UTC';\n" + q, "-noheader", "-list").splitlines()
    print(f"{datetime.now():%Y-%m-%d %H:%M}{'':44}" + "".join(f"{f'{d:g} d' + (f' to {a.before:g} d ago' if a.before else ''):36}" for d in a.days))
    for i, (k, _) in enumerate(REPORT):
        print(f"{k:60}" + "".join(f"{got[i + n * len(REPORT)]:35} " for n in range(len(a.days))))


if __name__ == "__main__":
    main()
