#!/usr/bin/env python3
"""k8s-upgrade.sh's load, watch and check.

  k8s-upgrade.py load ME ALL...       in a pod, on the volume at /data every pod of ALL shares: fsx again and again on a
                                      file of its own, a ledger of numbered lines, each fsynced, over one descriptor held
                                      throughout, and the other pods' ledgers read as they grow. Once /data/stop exists each
                                      pod says what it wrote and checks every pod's files against that. A line that starts
                                      "error" is a failure; "progress" says how far it is.
  k8s-upgrade.py watch FILE           writes each pod event of `kubectl get pods -A -w --output-watch-events -o json` on
                                      its input to FILE, a line each with the time it came
  k8s-upgrade.py together FILE T [killed]
                                      checks FILE's events since time T: every node's mounter pod and node plugin pod
                                      restarted, never both down at once; and, but with killed, no two daemon pods down at once
  k8s-upgrade.py selftest
"""
import hashlib, json, os, subprocess, sys, threading, time

DATA, FSX = os.environ.get("RS_LOAD_DATA", "/data"), os.environ.get("RS_LOAD_FSX", "/fsx")


def parse(text, tag):
    """The count of a ledger's whole lines, which must be `tag 1`, `tag 2`..., and an error or None."""
    lines = text.split("\n")
    for i, l in enumerate(lines[:-1], 1):
        if l != f"{tag} {i}":
            return i - 1, f"line {i} reads {l[:80]!r}"
    return len(lines) - 1, None


def load(me, everyone):
    errors, stopping, runs = [], threading.Event(), [0]

    def error(what):
        errors.append(what)
        print("error", time.strftime("%T", time.gmtime()), what, flush=True)

    def fsx():
        while not stopping.is_set():
            seed = runs[0] + 1
            cmd = [FSX, "-q", "-e", "1", "-N", "1500", "-S", str(seed), "-P", "/tmp"] + (["-c", "40"] if seed % 2 else [])
            p = subprocess.run(cmd + [f"{DATA}/fsx-{me}"], capture_output=True, text=True)
            if p.returncode:
                return error(f"fsx seed {seed} exits {p.returncode}: {(p.stdout + p.stderr)[-3000:]}")
            runs[0] = seed
            time.sleep(0.2)

    def read():
        seen = dict.fromkeys(everyone, 0)
        while not stopping.is_set():
            for tag in everyone:
                try:
                    n, bad = parse(open(f"{DATA}/ledger-{tag}").read(), tag)
                except FileNotFoundError:
                    continue
                except (OSError, UnicodeDecodeError) as e:
                    error(f"reading {tag}'s ledger: {e}")
                    continue
                if bad or n < seen[tag]:
                    error(f"{tag}'s ledger: {bad or f'{n} lines, {seen[tag]} before'}")
                seen[tag] = max(seen[tag], n)
            time.sleep(2)

    dev, n, longest, said, at = os.stat(DATA).st_dev, 0, 0.0, 0.0, time.monotonic()
    fd = os.open(f"{DATA}/ledger-{me}", os.O_WRONLY | os.O_CREAT | os.O_APPEND, 0o644)
    threads = [threading.Thread(target=f) for f in (fsx, read)]
    for t in threads:
        t.start()
    while not os.path.exists(f"{DATA}/stop"):
        try:
            os.write(fd, f"{me} {n + 1}\n".encode())
            n += 1
            os.fsync(fd)
            if os.stat(DATA).st_dev != dev:
                error("the volume was mounted again")
                dev = os.stat(DATA).st_dev
        except OSError as e:
            error(f"ledger line {n}: {e}")
            time.sleep(1)
        now = time.monotonic()
        longest = max(longest, now - at)
        if now - said >= 3:
            said = now
            print(f"progress {n} lines, {runs[0]} fsx runs, longest wait {longest:.1f} s", flush=True)
        time.sleep(0.05)
        at = time.monotonic()
    stopping.set()
    for t in threads:
        t.join()
    try:
        os.close(fd)
        with open(f"{DATA}/fsx-{me}", "rb") as f:
            total = hashlib.sha256(f.read()).hexdigest()
        with open(f"{DATA}/said-{me}.tmp", "w") as f:
            json.dump({"lines": n, "fsx": total}, f)
            f.flush()
            os.fsync(f.fileno())
        os.rename(f"{DATA}/said-{me}.tmp", f"{DATA}/said-{me}")
        end = time.monotonic() + 240
        for tag in everyone:
            while not os.path.exists(f"{DATA}/said-{tag}"):
                if time.monotonic() > end:
                    raise OSError(f"{tag} never said what it wrote")
                time.sleep(0.5)
            said = json.load(open(f"{DATA}/said-{tag}"))
            got, bad = parse(open(f"{DATA}/ledger-{tag}").read(), tag)
            if bad or got != said["lines"]:
                error(f"{tag}'s ledger holds {got} lines of {said['lines']} fsynced: {bad}")
            if hashlib.sha256(open(f"{DATA}/fsx-{tag}", "rb").read()).hexdigest() != said["fsx"]:
                error(f"{tag}'s fsx file reads other bytes here than there")
    except OSError as e:
        error(f"the last check: {e}")
    print(f"end: {n} lines, {runs[0]} fsx runs, longest wait {longest:.1f} s, {len(errors)} errors", flush=True)
    return bool(errors)


def watch(path):
    dec, buf = json.JSONDecoder(), ""
    with open(path, "w", buffering=1) as out:
        while chunk := os.read(0, 1 << 16).decode(errors="replace"):
            buf += chunk
            while buf := buf.lstrip():
                try:
                    ev, end = dec.raw_decode(buf)
                except ValueError:
                    break
                buf, p = buf[end:], ev["object"]
                m, labels = p["metadata"], p["metadata"].get("labels", {})
                ready = any(c["type"] == "Ready" and c["status"] == "True" for c in p.get("status", {}).get("conditions", []))
                going = ev["type"] == "DELETED" or bool(m.get("deletionTimestamp"))
                cs = p.get("status", {}).get("containerStatuses", [])
                running = bool(cs) and all("running" in c.get("state", {}) for c in cs)
                out.write(json.dumps({"t": time.time(), "name": m["name"], "app": labels.get("app.kubernetes.io/name", ""), "node": p["spec"].get("nodeName") or "",
                                      "daemon": labels.get("rock-solid.io/node", ""),
                                      "going": going, "ready": ready and not going, "up": running and not going}) + "\n")


CLIENTS = ("rock-solid-mounter", "rock-solid-csi-node")


def together(events, since, killed):
    """What is wrong in the pods' events since a time: a slot, a DaemonSet's place on a node, is down while no pod of it is up,
    its containers running. A client pod may go only while the node's other one is ready, which its probe says once that holds
    or serves every mount."""
    pods, slots, down, restarts, bad, ready, gone = {}, set(), set(), {}, [], {}, set()
    for e in events:
        slot = ("daemon", e["daemon"]) if e["daemon"] else (e["app"], e["node"]) if e["app"] in CLIENTS and e["node"] else None
        if not slot:
            continue
        if e["going"] and e["name"] not in gone:
            gone.add(e["name"])
            other = next((app for app in CLIENTS if e["app"] in CLIENTS and app != e["app"]), None)
            if other and e["t"] >= since and not any(up and of == (other, e["node"]) for of, up in ready.values()):
                bad.append(f"the {e['app']} pod of {e['node']} went at {time.strftime('%T', time.gmtime(e['t']))} while its {other} pod was not ready")
        ready[e["name"]] = (slot, e["ready"])
        pods[e["name"]] = (slot, e["up"])
        slots.add(slot)
        was, down = down, {s for s in slots if not any(up and of == s for of, up in pods.values())}
        if e["t"] < since or down == was:
            continue
        for s in down - was:
            restarts[s] = restarts.get(s, 0) + 1
        at = time.strftime("%T", time.gmtime(e["t"]))
        for _, node in slots:
            if all((app, node) in down for app in CLIENTS) and f"at {at} {node}" not in "".join(bad):
                bad.append(f"at {at} {node} had neither its mounter pod nor its node plugin pod")
        d = sorted(n for app, n in down if app == "daemon")
        if len(d) > 1 and not killed:
            bad.append(f"at {at} the daemon pods of nodes {', '.join(d)} were down together")
    bad += [f"{app} {node} never restarted" for app, node in sorted(slots) if not restarts.get((app, node))]
    if not slots:
        bad.append("no pod was seen")
    return bad, restarts


def selftest():
    def ev(t, name, up, app="", node="", daemon=""):
        return {"t": t, "name": name, "up": up, "ready": up, "going": not up, "app": app, "node": node, "daemon": daemon}
    m, c = CLIENTS
    start = [ev(1, "m1", True, m, "a"), ev(1, "c1", True, c, "a"), ev(1, "d1", True, daemon="1"), ev(1, "d2", True, daemon="2")]
    def roll(t, name, **k):
        return [ev(t, name, False, **k), ev(t + 2, name + "x", True, **k)]
    good = start + roll(10, "d1", daemon="1") + roll(20, "d2", daemon="2") + roll(30, "m1", app=m, node="a") + roll(40, "c1", app=c, node="a")
    assert together(good, 5, False)[0] == [], together(good, 5, False)
    assert "never restarted" in together(good[:-2], 5, False)[0][0]
    both = sorted(good[:-4] + roll(30, "m1", app=m, node="a") + roll(31, "c1", app=c, node="a"), key=lambda e: e["t"])
    assert any("neither" in b for b in together(both, 5, False)[0])
    # The plugin's restart takes the mounter's readiness for a while, as it should; a mounter that goes before the new plugin is ready loses mounts.
    unready = [{**ev(41, "m1x", True, m, "a"), "ready": False}, {**ev(41.5, "c1x", True, c, "a"), "ready": False}]
    held = sorted(good + unready + [ev(44, "c1x", True, c, "a"), ev(45, "m1x", True, m, "a")], key=lambda e: e["t"])
    assert together(held, 5, False)[0] == [], together(held, 5, False)
    early = sorted(good + unready + [ev(43, "m1x", False, m, "a")], key=lambda e: e["t"])
    early = [e for e in early if not (e["name"] == "c1x" and e["ready"])]
    assert any("was not ready" in b for b in together(early, 5, False)[0]), together(early, 5, False)
    two = sorted(good[:4] + good[8:] + roll(10, "d1", daemon="1") + roll(11, "d2", daemon="2"), key=lambda e: e["t"])
    assert any("together" in b for b in together(two, 5, False)[0]) and together(two, 5, True)[0] == []
    assert parse("a 1\na 2\n", "a") == (2, None) and parse("a 1\na 3\n", "a")[1] and parse("a 1\n\0\0\0\n", "a")[1] and parse("a 1\na", "a") == (1, None)


if __name__ == "__main__":
    match sys.argv[1:]:
        case ["load", me, *everyone]:
            sys.exit(load(me, everyone))
        case ["watch", path]:
            watch(path)
        case ["together", path, since, *killed]:
            bad, restarts = together(map(json.loads, open(path)), float(since), killed == ["killed"])
            print("\n".join(bad) or "pods restarted, times down: " + ", ".join(f"{a.removeprefix('rock-solid-')} {n} {k}" for (a, n), k in sorted(restarts.items())))
            sys.exit(bool(bad))
        case ["selftest"]:
            selftest()
        case _:
            sys.exit(__doc__)
