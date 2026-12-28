#!/usr/bin/env python3
# review/rate.py SEEDS PROCS [MUTANT...]: how many seeds of the gone run fail with each mutant, with the filter and without it.
import subprocess, sys, os, re, concurrent.futures as cf
L, T, H = ("internal/disklog/recovery_lost.go", "internal/disklog/recovery_tail.go", "internal/disklog/recovery_held.go")
M = {
 "none": None,
 "guard-out": (T, "return best >= 0 && !asked[best]", "return best >= 0"),
 "mark-out": (T, "|| past || pos", "|| past && false || pos"),
 "sector-out": (H, "\t\tr.halves = append(r.halves, foundHeader{segment: s, block: r.scanEnd, blank: true})\n", ""),
 "front-off": (L, "if j < 0 || h.dead != 0 ||", "if true || h.dead != 0 ||"),
 "asks-off": (L, "if (f.hi > r.durable || r.lostIn(f, after)) &&", "if false &&"),
 "past-end-off": (L, "if k < 0 && !h.read &&", "if false && k < 0 && !h.read &&"),
 "blank-off": (H, "if img != nil {\n\t\tr.halves", "if false {\n\t\tr.halves"),
 "halves-off": (T, "if _, ok := ends(f.segment); ok {\n\t\t\tr.erase", "if _, ok := ends(f.segment); ok {\n\t\t} else if false {\n\t\t\tr.erase"),
 "dead-off": (L, "\t\t\tmaybe = append(maybe, f)\n", ""),
 "settle-sure": (L, "if sure > 0 && sure < len(r.dead) {", "if false {"),
 "waits-gone": (H, "!r.passes(d.Record.LSN, false)", "!r.passes(d.Record.LSN, true)"),
}
seeds, procs = int(sys.argv[1]), int(sys.argv[2])
first = int(os.environ.get("RV_FIRST", "40000000"))
env = dict(os.environ, GOMEMLIMIT="1GiB", GOMAXPROCS="1")
for name in sys.argv[3:] or M:
    m = M[name]
    if m:
        s = open(m[0]).read(); assert s.count(m[1]) == 1, (name, s.count(m[1])); open(m[0], "w").write(s.replace(m[1], m[2]))
    try:
        p = subprocess.run(["go", "test", "-c", "-o", "/tmp/rate.test", "./internal/disklog"], capture_output=True, text=True)
        if p.returncode: print("RATE", name, "BUILD", p.stderr[:500], flush=True); continue
    finally:
        if m: open(m[0], "w").write(s)
    for nofilter in ("", "1"):
        def run(i):
            return subprocess.run(["/tmp/rate.test", "-test.v", "-test.timeout", "100m", "-test.run", "^TestGoneRate$"], cwd="internal/disklog", capture_output=True, text=True,
              env=dict(env, RV_FIRST=str(first + i * (seeds // procs)), RV_SEEDS=str(seeds // procs), RV_NOFILTER=nofilter)).stdout
        outs = list(cf.ThreadPoolExecutor(procs).map(run, range(procs)))
        bad = sum(int(x) for o in outs for x in re.findall(r"RATE failed (\d+)", o)); beyond = sum(int(x) for o in outs for x in re.findall(r"beyond:(\d+)", o))
        done = len([o for o in outs if "RATE failed" in o])
        print(f"MUTRATE {name} filter {'off' if nofilter else 'on'}: {bad} of {seeds} failed, {beyond} left out, {done}/{procs} parts", flush=True)
        if name == "none" or done < procs:
            for o in outs: print("\n".join(o.split("\n")[:18])[:3000], flush=True)
