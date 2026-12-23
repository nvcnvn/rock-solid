#!/usr/bin/env python3
"""The numbers of scripts/rwx-bench.sh: what it samples around each workload, and its report.

  quiet DEVICE CORES           exit 1 while others use more than CORES of cpu, or the drive, over 5 s
  snap before|after OUT DEVICE MOUNTS NAME=PID... [@NAME=HOST:PORT...]   the counters around a workload
  meta create|stat|unlink DIR N    one client's calls, ns per call on stdout
  fio|calls|pgbench|seconds ...    one workload's result as JSON, from what its two clients wrote
  row SYSTEM ROUND WORKLOAD RESULT BEFORE AFTER [PROFILE-DIR BINARY]   one line of results.jsonl
  gap KILL-MS LOG...           the longest time each client waited around the kill, as JSON
  report RESULTS               the tables
  --selftest
"""
import glob, json, os, re, signal, statistics, subprocess, sys, time, urllib.request

BAR = 80  # percent of NFS's speed: docs/design/roadmap.md, "The v0.1.0 bar"
ORDER = ["seqwrite-1m", "seqread-1m-cold", "seqread-1m-warm", "randread-4k-qd1-cold", "randread-4k-qd1-warm",
         "randread-4k-qd32-cold", "randread-4k-qd32-warm", "randwrite-4k-qd1", "randwrite-4k-qd32",
         "create", "stat", "unlink", "pgbench", "git-clone", "go-build"]
SYSTEMS = ["nfs", "rs1", "rs3", "longhorn"]
OURS = ("rs1", "rs3")
SHOWN = {"rs3": "rs3 (three copies on this one drive)"}
ROUNDS = 3  # fewer of any system are no result
NOT_WORKLOADS = ("stall", "first-create")


def disk(device):
    """The whole drive's counters: flushes are counted on the drive, never on its partitions."""
    for line in open("/proc/diskstats"):
        f = line.split()
        if f[2] == device:
            n = [int(x) for x in f[3:]] + [0] * 6
            return {"reads": n[0], "read_kib": n[2] / 2, "read_ms": n[3], "writes": n[4], "write_kib": n[6] / 2,
                    "write_ms": n[7], "busy_ms": n[9], "flushes": n[15], "flush_ms": n[16]}
    sys.exit(f"rwx-bench: no {device} in /proc/diskstats")


def cpu_s(pid):
    """Seconds of cpu a process used, 0 once it is gone."""
    try:
        f = open(f"/proc/{pid}/stat").read().rsplit(")", 1)[1].split()
    except OSError:
        return 0
    return (int(f[11]) + int(f[12])) / os.sysconf("SC_CLK_TCK")


def nfs_rpcs(text, mounts):
    """Every RPC the NFS mounts sent, by operation, from /proc/self/mountstats."""
    out, inside = {}, False
    for line in text.splitlines():
        f = line.split()
        if line.startswith("device "):
            inside = f[4] in mounts
        elif inside and len(f) > 8 and re.fullmatch(r"[A-Z_]+:", f[0]):
            out[f[0][:-1]] = out.get(f[0][:-1], 0) + int(f[1])
    return out


def answered(addrs):
    """FUSE requests the client daemons answered; each asks its daemon again until the answer is newer than the call,
    as a daemon repeats one for a second."""
    n = 0
    for a in addrs:
        while True:
            t = time.clock_gettime(time.CLOCK_BOOTTIME)
            facts = json.load(urllib.request.urlopen(f"http://{a}/facts", timeout=10))
            if facts.get("answer_age_us", 0) <= 1e6 * (time.clock_gettime(time.CLOCK_BOOTTIME) - t):
                break
            time.sleep(0.1)
        n += sum(m.get("answered", 0) for m in facts.get("mounts") or [])
    return n


def snap(when, out, device, mounts, *names):
    """The counters, when "before" a workload the daemons' answers first and after it last, so the wait for them is in neither."""
    addrs = [n.partition("=")[2] for n in names if n.startswith("@")]
    s = {"fuse": answered(addrs)} if when == "before" else {}
    s.update(at=time.time(), boot_us=time.clock_gettime(time.CLOCK_BOOTTIME) * 1e6, disk=disk(device), cpu={})
    s["rpcs"] = sum(nfs_rpcs(open("/proc/self/mountstats").read(), mounts.split(",")).values())
    for p in os.listdir("/proc"):
        role = p.isdigit() and {"nfsd": "nfsd", "ganesha.nfsd": "ganesha", "longhorn": "longhorn"}.get(comm(p))
        if role:
            s["cpu"][role] = s["cpu"].get(role, 0) + cpu_s(p)
    for name, _, pid in (n.partition("=") for n in names if not n.startswith("@")):
        role = name.rsplit("-", 1)[0]
        s["cpu"][role] = s["cpu"].get(role, 0) + cpu_s(pid)
    if when == "after":
        s["fuse"] = answered(addrs)
    json.dump(s, open(out, "w"))


def comm(pid):
    try:
        return open(f"/proc/{pid}/comm").read().strip()
    except OSError:
        return ""


def quiet(device, cores):
    def busy():
        f = [int(x) for x in open("/proc/stat").readline().split()[1:9]]
        return (sum(f) - f[3] - f[4]) / os.sysconf("SC_CLK_TCK")
    a, d, t = busy(), disk(device), time.time()
    time.sleep(5)
    s, e = time.time() - t, disk(device)
    used, mib = (busy() - a) / s, (e["read_kib"] + e["write_kib"] - d["read_kib"] - d["write_kib"]) / 1024 / s
    print(f"{used:.2f} cores and {mib:.1f} MiB/s of the drive in use")
    sys.exit(used > float(cores) or mib > 5)


def meta(call, d, n):
    n = int(n)

    def create(p):
        fd = os.open(p, os.O_CREAT | os.O_EXCL | os.O_WRONLY, 0o644)
        os.write(fd, b"x" * 100)
        os.close(fd)
    f = {"create": create, "stat": os.stat, "unlink": os.unlink}[call]
    if call == "create":
        os.mkdir(d)
    names = [f"{d}/f{i}" for i in range(n)]
    t = time.perf_counter_ns()
    for p in names:
        f(p)
    print((time.perf_counter_ns() - t) / n)
    if call == "unlink":
        os.rmdir(d)


def fio_result(unit, *paths):
    """Both clients' fio: the sum of their rates, the mean latency over all their operations."""
    value = ops = lat = p99 = 0
    for p in paths:
        text = open(p).read()
        j = json.loads(text[text.index("{"):])["jobs"][0]
        if j["error"]:
            sys.exit(f"rwx-bench: fio failed with error {j['error']}: {p}")
        d = max(j["read"], j["write"], key=lambda x: x["total_ios"])
        value += d["bw_bytes"] / 2**20 if unit == "MiB/s" else d["iops"]
        ops += d["total_ios"]
        lat += d["clat_ns"]["mean"] / 1000 * d["total_ios"]
        p99 = max(p99, d["clat_ns"]["percentile"]["99.000000"] / 1000)
    return {"value": value, "unit": unit, "ops": ops, "lat_us": lat / ops, "p99_us": p99}


def calls_result(n, *ns):
    """Both clients' metadata calls, N each, from their ns per call."""
    ns = [float(open(p).read()) for p in ns]
    return {"value": sum(1e9 / x for x in ns), "unit": "calls/s", "ops": int(n) * len(ns), "lat_us": statistics.mean(ns) / 1000}


def pgbench_result(*paths):
    value = ops = 0
    lat = []
    for p in paths:
        text = open(p).read()
        value += float(re.search(r"^tps = ([\d.]+)", text, re.M)[1])
        ops += int(re.search(r"actually processed: (\d+)", text)[1])
        lat.append(float(re.search(r"^latency average = ([\d.]+) ms", text, re.M)[1]) * 1000)
        failed = re.search(r"failed transactions: (\d+)", text)
        if failed and int(failed[1]):
            sys.exit(f"rwx-bench: pgbench failed {failed[1]} transactions: {p}")
    return {"value": value, "unit": "tps", "ops": ops, "lat_us": statistics.mean(lat)}


def seconds_result(ops, *paths):
    """The slower client's seconds; ops is what one operation is counted by."""
    return {"value": max(float(open(p).read()) for p in paths), "unit": "s", "ops": int(ops)}


LAYERS = [("frontend/fuse", "FUSE device"), ("driver/tcp", "network"), ("driver/uring", "disk I/O"), ("fsclient", "file system client"),
          ("chunkstore", "chunk store"), ("disklog", "disk log"), ("lsm", "index"), ("raftshard", "Raft"), ("third_party/raft", "Raft"),
          ("internal/meta", "metadata"), ("internal/trace", "trace rings"), ("internal/node", "node"), ("internal/loop", "event loop"),
          ("cmd/rock-solid", "event loop")]


def layer(frames):
    """The part of rock-solid the innermost of its own functions on the stack belongs to; and whether the kernel ran."""
    kernel = "yscall" in frames[0]
    for f in frames:
        for key, name in LAYERS:
            if key in f:
                return name, kernel
    return "Go runtime", kernel


def layers(traces):
    """Shares of a profile by part, from `go tool pprof -traces -unit=ms`."""
    total, by, kernel = 0.0, {}, 0.0
    for block in re.split(r"^-+\+-+$", traces, flags=re.M)[1:]:
        lines = [x.strip() for x in block.splitlines() if x.strip()]
        # Dumping the rings and writing the profile are the measurement's own.
        if any("(*Ring).Dump" in x or "serveRings" in x or "runtime/pprof" in x for x in lines):
            continue
        m = lines and re.match(r"([\d.]+)ms\s+(.+)", lines[0])
        if not m:
            continue
        ms = float(m[1])
        name, k = layer([m[2]] + lines[1:])
        total += ms
        by[name] = by.get(name, 0) + ms
        kernel += ms * k
    return {"ms": total, "kernel": kernel, "by": by}


def sends(text, start, end):
    """Messages its loops sent from start to end, in µs of the boot clock, from a GET /rings dump taken after it: each
    loop's rate over what its ring still holds of that time, for all of it."""
    loops = {}
    for line in text.splitlines():
        f = line.split(None, 5)
        if len(f) >= 5 and f[0].isdigit():
            loops.setdefault(f[1], []).append((int(f[0]), f[4] == "NetSend"))
    n = 0
    for rs in loops.values():
        lo = max(start, rs[0][0])
        if lo < end:
            n += sum(s for t, s in rs if lo <= t <= end) / (end - lo) * (end - start)
    return n


def profile(d, binary, start, end):
    """Each role's cpu by part and messages sent from start to end, from the profiles and rings in d, one of each per daemon."""
    out = {}
    for p in sorted(glob.glob(f"{d}/*.pprof")):
        name = os.path.basename(p)[:-6]
        r = out.setdefault(name.rsplit("-", 1)[0], {"ms": 0, "kernel": 0, "by": {}, "sends": 0})
        t = subprocess.run(["go", "tool", "pprof", "-traces", "-unit=ms", binary, p], capture_output=True, text=True)
        if t.returncode:
            print(f"rwx-bench: no profile of {name}: {t.stderr.strip()[-200:]}", file=sys.stderr)
            continue
        l = layers(t.stdout)
        r["ms"] += l["ms"]
        r["kernel"] += l["kernel"]
        for k, v in l["by"].items():
            r["by"][k] = r["by"].get(k, 0) + v
        if os.path.exists(f"{d}/{name}.rings"):
            r["sends"] += sends(open(f"{d}/{name}.rings").read(), start, end)
    return out


def row(system, rnd, workload, result, before, after, *prof):
    r, a, b = (json.load(open(p)) for p in (result, before, after))
    s, ops = b["at"] - a["at"], max(r["ops"], 1)
    d = {k: b["disk"][k] - a["disk"][k] for k in a["disk"]}
    r.update(system=system, round=rnd, workload=workload, seconds=s, per_op={
        "fuse": (b["fuse"] - a["fuse"]) / ops, "rpcs": (b["rpcs"] - a["rpcs"]) / ops, "flushes": d["flushes"] / ops,
        "writes": d["writes"] / ops, "write_kib": d["write_kib"] / ops, "read_kib": d["read_kib"] / ops,
        "drive_us": 1000 * (d["read_ms"] + d["write_ms"] + d["flush_ms"]) / ops,
        "cpu_us": {k: 1e6 * max(0, v - a["cpu"].get(k, 0)) / ops for k, v in b["cpu"].items()}}, busy=d["busy_ms"] / 10 / s)
    if prof:
        r["profile"] = profile(*prof, a["boot_us"], b["boot_us"])
        for p in r["profile"].values():
            p["sends"] /= ops
    print(json.dumps(r))


def gap(kill, *logs):
    """The longest time between two completions of each client that ends after the kill, and before it; fio's latency
    logs in epoch ms."""
    kill, out = float(kill), {"stall_ms": 0, "usual_ms": 0, "clients": []}
    for log in logs:
        at = sorted(int(line.split(",")[0]) for line in open(log) if line.strip())
        gaps = [(b, b - a) for a, b in zip(at, at[1:])]
        if not any(t < kill for t in at) or not any(t > kill for t in at):
            sys.exit(f"rwx-bench: {log} has no I/O on both sides of the kill")
        out["clients"].append(max(g for t, g in gaps if t > kill))
        out["usual_ms"] = max([out["usual_ms"]] + [g for t, g in gaps if t <= kill])
    out["stall_ms"] = max(out["clients"])
    print(json.dumps(out))


def speed(r, base):
    """r's speed in percent of base's; seconds are better when fewer."""
    return 100 * (base["value"] / r["value"] if r["unit"] == "s" else r["value"] / base["value"])


def medians(rows):
    """Each (workload, system)'s median row, with the spread of its value and its counters' medians."""
    groups, out = {}, {}
    for r in rows:
        if r["workload"] not in NOT_WORKLOADS and r["round"] != "profile":
            groups.setdefault((r["workload"], r["system"]), []).append(r)
    for k, g in groups.items():
        v = [r["value"] for r in g]
        m = dict(g[0], value=statistics.median(v), n=len(g), spread=100 * (max(v) - min(v)) / statistics.median(v))
        for f in ("lat_us", "p99_us", "busy"):
            if f in g[0]:
                m[f] = statistics.median(r[f] for r in g)
        m["per_op"] = {f: statistics.median(r["per_op"][f] for r in g) for f in g[0]["per_op"] if f != "cpu_us"}
        m["per_op"]["cpu_us"] = {f: statistics.median(r["per_op"]["cpu_us"].get(f, 0) for r in g) for f in g[0]["per_op"]["cpu_us"]}
        out[k] = m
    return out


def against(rows):
    """Each (workload, system)'s speed in percent of NFS's of the same round, sorted: rounds, unlike two medians, share
    the drive's slow spells."""
    base = {(r["workload"], r["round"]): r for r in rows if r["system"] == "nfs"}
    out = {}
    for r in rows:
        b = base.get((r["workload"], r["round"]))
        if b and r["system"] != "nfs" and r["workload"] not in NOT_WORKLOADS and r["round"] != "profile":
            out.setdefault((r["workload"], r["system"]), []).append(speed(r, b))
    return {k: sorted(v) for k, v in out.items()}


def verdict(work, ps):
    """Where the rounds put a workload of rock-solid's: a warm read is NFS from the server's memory, which it does not count against."""
    if work.endswith("-warm"):
        return "not counted"
    return "below" if ps[-1] < BAR else "within" if ps[0] >= BAR else "undecided"


def percent(ps):
    """The rounds' median, and from the least to the most when they differ; cut, not rounded, so 79.6 never reads as the bar."""
    return f"{int(statistics.median(ps))}%" + (f" ({int(ps[0])} to {int(ps[-1])})" if int(ps[0]) != int(ps[-1]) else "")


def num(x):
    return f"{x:,.0f}" if x >= 100 else f"{x:.1f}" if x >= 10 else f"{x:.2f}"


def top(p, n=4):
    s = sorted(p["by"].items(), key=lambda x: -x[1])[:n]
    return ", ".join(f"{k} {100 * v / p['ms']:.0f}%" for k, v in s) + f"; {100 * p['kernel'] / p['ms']:.0f}% in system calls" if p["ms"] else "idle"


def excess(m, base):
    """What an operation of m costs most above one of base, largest first: a cost of base's too small to compare is left out.
    Only what both have: a FUSE request is no RPC, and NFS's client works in the kernel, where its cpu is not counted."""
    def costs(r):
        o = r["per_op"]
        return {"KiB written": o["write_kib"], "KiB read": o["read_kib"], "flushes": o["flushes"],
                "server cpu": sum(v for k, v in o["cpu_us"].items() if k != "client")}
    a, b = costs(m), costs(base)
    x = sorted(((a[k] / b[k], k) for k in a if b[k] >= 0.1 and a[k] >= 1.3 * b[k]), reverse=True)
    return ", ".join(f"{k} x{v:.1f}" if v < 100 else f"{k} over x100" for v, k in x) or "no more of anything counted: it waits longer for each"


def by_kill(rows):
    """(system, what was killed, its rounds' stalls in s, longest first), each system's worst kill first."""
    groups = {}
    for r in rows:
        if r["workload"] == "stall":
            groups.setdefault((r["system"], r["killed"]), []).append(r["stall_ms"] / 1000)
    return sorted(((s, k, sorted(g, reverse=True)) for (s, k), g in groups.items()), key=lambda x: (SYSTEMS.index(x[0]), -x[2][0]))


def first_creates(rows):
    out = {}
    for r in rows:
        if r["workload"] == "first-create":
            out.setdefault(r["system"], []).append(r["seconds"])
    return out


def summary(rows, med, works):
    """The page's first lines: the bar, the stalls and, worst first, what each workload under the bar costs above NFS."""
    print("## In a minute\n")
    pct = against(rows)
    for s in OURS:
        p = {w: pct[w, s] for w in works if (w, s) in pct}
        if not p:
            continue
        of = {v: sorted((statistics.median(p[w]), w) for w in p if verdict(w, p[w]) == v) for v in ("within", "below", "undecided", "not counted")}
        print(f"- **{SHOWN.get(s, s)}**: of {len(p) - len(of['not counted'])} workloads {len(of['within'])} within the bar, at least {BAR}% of NFS's speed in every round, "
              f"{len(of['below'])} below it in every round, {len(of['undecided'])} undecided.")
        for v in ("below", "undecided"):
            for _, w in of[v]:
                print(f"  - {v}: {w} {percent(p[w])}: {excess(med[w, s], med[w, 'nfs'])}; the drive {med[w, s]['busy']:.0f}% busy, NFS {med[w, 'nfs']['busy']:.0f}%")
        if of["not counted"]:
            print("  - from the server's memory on NFS, by design not cached here, so not counted: " + ", ".join(f"{w} {percent(p[w])}" for _, w in of["not counted"]))
    stalls = by_kill(rows)
    if stalls:
        print("- **Stall**, the longest of all rounds (median):")
        for s, k, g in stalls:
            print(f"  - {s} {g[0]:.1f} s ({statistics.median(g):.1f}): {k}")
    first = first_creates(rows)
    if first:
        print("- **First create** after the servers and clients all started, before any workload, the longest: "
              + ", ".join(f"{s} {max(first[s]):.1f} s" for s in SYSTEMS if s in first) + ".")
    print()


def table(head, rows):
    print("| " + " | ".join(head) + " |\n|" + "---|" * len(head))
    for r in rows:
        print("| " + " | ".join(r) + " |")
    print()


def report(path):
    rows = [json.loads(x) for x in open(path)]
    med = medians(rows)
    names = [s for s in SYSTEMS if any(r["system"] == s for r in rows)]
    works = [w for w in ORDER if any(k[0] == w for k in med)]
    n = [med[w, s]["n"] if (w, s) in med else 0 for w in works for s in names]
    rounds = f"{min(n)} to {max(n)} rounds" if n and min(n) < max(n) else f"{n[0]} round{'s' * (n[0] != 1)}" if n else "no rounds"
    fewest = min(n + [len(g) for _, _, g in by_kill(rows)] or [0])
    if fewest < ROUNDS:
        print(f"NOT A RESULT: a figure below has {fewest} of the {ROUNDS} rounds one takes. It shows whether we are near the bar, never a number to quote.\n")
    summary(rows, med, works)
    print(f"## Speed: both clients at once, median of {rounds} (spread, (max - min) / median)\n")
    print(f"Percent of NFS: of the same round, their median (least to most). **below**: under {BAR}% in every round; **undecided**: on both "
          "sides of it, so the row needs more rounds; warm: from the server's memory on NFS, by design not cached here, so no verdict.\n")
    pct = against(rows)
    out = []
    for w in works:
        line = [w]
        line.append(next(med[w, s]["unit"] for s in names if (w, s) in med))
        for s in names:
            m = med.get((w, s))
            cell = "-" if not m else num(m["value"]) + (f" ±{m['spread']:.0f}%" if m["n"] > 1 else "")
            if (w, s) in pct:
                v = verdict(w, pct[w, s]) if s in OURS else ""
                cell += f", {percent(pct[w, s])} of NFS" + {"below": " **below**", "undecided": " **undecided**", "not counted": " (warm)"}.get(v, "")
            line.append(cell)
        out.append(line)
    table(["workload", "unit"] + [SHOWN.get(s, s) for s in names], out)
    stalls = [r for r in rows if r["workload"] == "stall"]
    if stalls:
        print("## Stall: the longest wait of either client's 4K I/O when what serves the data is killed\n")
        table(["system", "killed", "longest", "median", "each round", "longest wait before the kill"], [
            [s, k, f"{g[0]:.2f} s", f"{statistics.median(g):.2f} s",
             ", ".join(f"{r['stall_ms'] / 1000:.2f}" for r in stalls if (r["system"], r["killed"]) == (s, k)),
             f"{max(r['usual_ms'] for r in stalls if (r['system'], r['killed']) == (s, k))} ms"] for s, k, g in by_kill(rows)])

    print("## What one operation costs\n")
    print("FUSE requests go from the client's kernel to its daemon on the same machine, RPCs over the network: the two don't compare. "
          "NFS's client works in the kernel, so its cpu is not counted; rock-solid's client daemon is. Drive µs: the drive's time for reads, writes and flushes "
          "of all copies, which overlap. An operation of git-clone is a file, of go-build a build.\n")
    out = []
    for w in works:
        for s in names:
            m = med.get((w, s))
            if m:
                o = m["per_op"]
                out.append([w, s, num(m["lat_us"]) if "lat_us" in m else "-", num(o["fuse"]) if o["fuse"] else "-", num(o["rpcs"]) if o["rpcs"] else "-", num(o["flushes"]), num(o["write_kib"]),
                            num(o["read_kib"]), num(o["drive_us"]), f"{m['busy']:.0f}%",
                            ", ".join(f"{k} {num(v)}" for k, v in o["cpu_us"].items() if v >= 0.05) or "-"])
    table(["workload", "system", "latency µs", "FUSE requests", "RPCs", "flushes", "KiB written", "KiB read", "drive µs", "drive busy", "cpu µs by daemon"], out)

    prof = {(r["workload"], r["system"]): r for r in rows if r.get("profile")}
    if prof:
        print("## Where rock-solid's cpu goes\n")
        print("Messages: sent by the clients' daemons / by the storage nodes, per operation, heartbeats included.\n")
        out = []
        for w in works:
            for s in names:
                r = prof.get((w, s))
                if r:
                    p = r["profile"]
                    c, n = p.get("client"), p.get("storage")
                    out.append([w, s, " / ".join(num(x["sends"]) for x in (c, n) if x), top(c) if c else "-", top(n) if n else "-"])
        table(["workload", "system", "messages", "client daemons", "storage nodes"], out)


def cleaned(d):
    """The cleanup of rwx-bench.sh, its own trap lines around a stand-in for the work, ends although the terminal hangs up
    twice and nobody reads what it prints."""
    sh = open(os.path.join(os.path.dirname(os.path.abspath(__file__)), "rwx-bench.sh")).read()
    begin = re.search(r"^cleanup\(\) \{\n(.*?set \+e)\n", sh, re.M | re.S).group(1)
    log = f"{d}/cleanup.log"
    p = subprocess.Popen(["bash", "-c", "set -euo pipefail\ncleanup() {\n" + begin + "\necho begun >>$0; sleep 0.5; echo a; echo b; false; echo ended >>$0\n}\n"
                          + "\n".join(re.findall(r"^trap .*", sh, re.M)) + "\necho up >>$0; sleep 5 & wait $!", log], stdout=subprocess.PIPE, stderr=subprocess.DEVNULL)
    p.stdout.close()

    def wait(word):
        for _ in range(500):
            if os.path.exists(log) and word in open(log).read():
                return
            time.sleep(0.01)
        assert False, f"the cleanup was cut short: no {word}"
    wait("up")
    p.send_signal(signal.SIGHUP)
    wait("begun")
    p.send_signal(signal.SIGHUP)
    wait("ended")
    assert p.wait() == 130


def selftest():
    import contextlib, io, tempfile
    d = tempfile.mkdtemp()

    def put(name, text):
        open(f"{d}/{name}", "w").write(text)
        return f"{d}/{name}"

    def shown(f, *a):
        o = io.StringIO()
        with contextlib.redirect_stdout(o):
            f(*a)
        return o.getvalue()
    # A client that waits 1.5 s around the kill at 1000, another 40 ms: the stall is the longest; 30 ms was usual.
    a = put("a.log", "970, 1, 0, 4096, 0\n1000, 1, 1, 4096, 0\n2500, 1, 0, 4096, 0\n2510, 1, 0, 4096, 0\n")
    b = put("b.log", "980, 1, 0, 4096, 0\n1020, 1, 0, 4096, 0\n")
    assert json.loads(shown(gap, "1000", a, b)) == {"stall_ms": 1500, "usual_ms": 30, "clients": [1500, 40]}
    try:
        shown(gap, "5000", a)
        assert False, "a log that ends before the kill was measured"
    except SystemExit:
        pass
    assert speed({"value": 12, "unit": "s"}, {"value": 9.6, "unit": "s"}) == 80
    assert speed({"value": 79, "unit": "IOPS"}, {"value": 100, "unit": "IOPS"}) == 79
    stats = "device x mounted on /m1 with fstype nfs4 statvers=1.1\n\tREAD: 5 5 0 1 1 1 1 1 0\n\tNULL: 1 1 0 1 1 1 1 1 0\n" \
            "device y mounted on /other with fstype nfs4 statvers=1.1\n\tREAD: 9 9 0 1 1 1 1 1 0\n"
    assert nfs_rpcs(stats, ["/m1"]) == {"READ": 5, "NULL": 1}
    t = layers("File: x\n-----------+-----\n     30ms   internal/runtime/syscall/linux.Syscall6\n             syscall.write\n"
               "             github.com/nvcnvn/rock-solid/internal/driver/tcp.(*Driver).flush\n             github.com/nvcnvn/rock-solid/internal/loop.(*Loop).Run\n"
               "-----------+-----\n     10ms   runtime.scanobject\n             runtime.gcDrain\n")
    assert t == {"ms": 40, "kernel": 30, "by": {"network": 30, "Go runtime": 10}}, t
    # The ring lost the first half of the workload, 100 to 300, and runs on past its end: one message in the half it has is two.
    assert sends("200 0 action pass=1 NetSend peer=1 msg=2\n250 0 event pass=2 NetRecv peer=1 msg=2\n400 0 action pass=3 NetSend peer=1 msg=2\n", 100, 300) == 2
    base = {"ops": 1, "lat_us": 1, "busy": 1, "workload": "randwrite-4k-qd1", "unit": "IOPS",
            "per_op": {k: 1 for k in ("fuse", "rpcs", "flushes", "writes", "write_kib", "read_kib", "drive_us")} | {"cpu_us": {"client": 2, "storage": 1}}}

    def told(*systems, extra=(), **kw):
        rows = [dict(base, system=s, round=str(i + 1), value=v, **kw) for s, vs in systems for i, v in enumerate(vs)]
        return shown(report, put("r.jsonl", "\n".join(map(json.dumps, rows + list(extra)))))
    # A round is held against NFS's of the same round: a slow spell both met is no loss, though the medians, 79 and 100, say so.
    text = told(("nfs", (100, 50, 900)), ("rs3", (79, 39, 700)), extra=[dict(base, system="rs3", round="profile", value=1)])
    assert "79.0 ±837%, 78% (77 to 79) of NFS **below**" in text and "of 1 workloads 0 within the bar" in text and "1 below it in every round, 0 undecided" in text, text
    # Rounds on both sides of the bar decide nothing, whatever their median says.
    text = told(("nfs", (100, 100, 100)), ("rs1", (70, 79, 81)), ("rs3", (81, 90, 85)))
    assert "79% (70 to 81) of NFS **undecided**" in text and "- undecided: randwrite-4k-qd1 79% (70 to 81): no more of" in text, text
    assert "**rs3 (three copies on this one drive)**: of 1 workloads 1 within the bar" in text and "85% (81 to 90) of NFS |" in text, text
    # 79.6 is below the bar, so it never reads as 80.
    assert "796, 79% of NFS **below**" in told(("nfs", (1000,)), ("rs1", (796,)))
    # A warm read is told, and no verdict.
    text = told(("nfs", (100,)), ("rs1", (17,)), workload="seqread-1m-warm")
    assert "17% of NFS (warm)" in text and "of 0 workloads 0 within" in text and "not counted: seqread-1m-warm 17%" in text and "**below** |" not in text, text
    # The worst kill comes first, by its longest round, not its median.
    kills = [dict(workload="stall", system="rs3", round=str(i), killed=k, stall_ms=ms, usual_ms=9)
             for k, g in (("other", (2200, 2300, 2900)), ("leader", (1900, 17700, 2000))) for i, ms in enumerate(g)]
    kills += [dict(workload="first-create", system="rs3", round=str(i), seconds=s) for i, s in enumerate((0.1, 15.2))]
    text = told(("nfs", (100,)), extra=kills)
    assert "  - rs3 17.7 s (2.0): leader\n  - rs3 2.9 s (2.3): other\n" in text and "rs3 15.2 s." in text, text
    assert "| rs3 | leader | 17.70 s | 2.00 s | 1.90, 17.70, 2.00 | 9 ms |" in text, text
    # Fewer than three rounds of any system are no result, whatever command measured them.
    full = ("nfs", (100, 100, 100))
    assert "NOT A RESULT" not in told(full, ("rs3", (90, 90, 90)))
    text = told(full, ("rs3", (90,)))
    assert "NOT A RESULT: a figure below has 1 of the 3" in text and "median of 1 to 3 rounds" in text, text
    assert "has 2 of the 3" in told(full, ("rs3", (90, 90, 90)), extra=kills[:2])
    cleaned(d)
    # The client daemon's cpu has no like on NFS, nor has a FUSE request.
    dear = dict(base, per_op=dict(base["per_op"], fuse=2, write_kib=8, cpu_us={"client": 50, "storage": 3}))
    nfs = dict(base, per_op=dict(base["per_op"], cpu_us={"nfsd": 1}))
    assert excess(dear, nfs) == "KiB written x8.0, server cpu x3.0", excess(dear, nfs)
    print("rwx-bench.py: ok")


def main():
    if len(sys.argv) < 2:
        sys.exit(__doc__)
    cmd, a = sys.argv[1], sys.argv[2:]
    results = {"fio": fio_result, "calls": calls_result, "pgbench": pgbench_result, "seconds": seconds_result}
    if cmd in results:
        print(json.dumps(results[cmd](*a)))
    else:
        {"quiet": quiet, "snap": snap, "meta": meta, "row": row, "gap": gap, "report": report, "--selftest": selftest}[cmd](*a)


main()
