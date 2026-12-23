#!/usr/bin/env python3
"""cloud-res.py: the resource ledger of a cloud machine, which env.sh links as ~/.claude/bin/res, the name every script books by. The
Mac's own serves other projects too and is not in this repository, so this is the part of it the scripts use, with its words, output and exit codes:
  run [--now] [--cpu N] [--mem GB] [--name TEXT] -- COMMAND...   runs COMMAND once N cpu and GB are free and no older request waits, and
                             exits as it does. --now exits 75 when that is not the case, keeping its caller's place in the line while the
                             caller asks again within 30 s
  ls                         capacity, what runs and what waits
--minutes and --first are taken and ignored. The capacity is RES_CPU and RES_MEM_GB, else the machine's own, less 2 GB for the session.
COMMAND runs in a process group of its own, which gets this program's TERM, INT and HUP. An entry lives as long as COMMAND does, so a killed
ledger process frees nothing that is still in use, and a machine that was paused or restarted needs no cleaning up."""
import argparse, contextlib, fcntl, json, os, signal, subprocess, sys, time

DIR = os.path.expanduser("~/.cache/rock-solid/ledger")
ASKS = 30


def capacity():
    gb = os.sysconf("SC_PAGE_SIZE") * os.sysconf("SC_PHYS_PAGES") // (1 << 30) - 1
    return int(os.environ.get("RES_CPU") or os.cpu_count()), int(os.environ.get("RES_MEM_GB") or gb - 1)


def born(pid):
    """born returns when a live process started, so that a reused pid is told from it; "" where /proc is missing, None for no process."""
    try:
        with open(f"/proc/{pid}/stat") as f:
            return f.read().rsplit(")", 1)[1].split()[19]
    except OSError:
        pass
    try:
        os.kill(pid, 0)
    except ProcessLookupError:
        return None
    except PermissionError:
        pass
    return "" if not os.path.isdir("/proc/self") else None


@contextlib.contextmanager
def ledger():
    """ledger gives the live entries, oldest request first, under the lock, and writes them back."""
    os.makedirs(DIR, exist_ok=True)
    with open(f"{DIR}/lock", "w") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        try:
            with open(f"{DIR}/entries.json") as f:
                entries = json.load(f)
        except (OSError, ValueError):
            entries = []
        entries = [e for e in entries if born(e["pid"]) == e["born"]]
        yield entries
        with open(f"{DIR}/entries.new", "w") as f:
            json.dump(entries, f)
        os.replace(f.name, f"{DIR}/entries.json")


def used(entries):
    on = [e for e in entries if e["runs"]]
    return sum(e["cpu"] for e in on), sum(e["mem"] for e in on)


def ls():
    cpu, gb = capacity()
    with ledger() as entries:
        c, m = used(entries)
        print(f"capacity {cpu} cpu {gb} GB; running {c} cpu {m} GB; free {cpu - c} cpu {gb - m} GB")
        for e in entries:
            if e["runs"] or time.time() - e["asked"] <= ASKS:
                print(f"  {'running' if e['runs'] else 'waiting'} {e['cpu']:5} cpu {e['mem']:5} GB {int(time.time() - e['at']) // 60:5}m  pid {e['pid']}  {e['name']}")


def admit(a, pid):
    """admit books the request for this process if it fits now, else keeps pid's place in the line."""
    cpu, gb = capacity()
    with ledger() as entries:
        now = time.time()
        mine = next((e for e in entries if not e["runs"] and (e["pid"], e["name"]) == (pid, a.name)), None)
        if not mine:
            mine = {"pid": pid, "born": born(pid), "name": a.name, "runs": False, "at": now}
            entries.append(mine)
        mine.update(cpu=a.cpu, mem=a.mem, asked=now)
        c, m = used(entries)
        older = any(not e["runs"] and now - e["asked"] <= ASKS for e in entries[:entries.index(mine)])
        if older or c + a.cpu > cpu or m + a.mem > gb:
            return False
        entries.remove(mine)
        entries.append(dict(mine, pid=os.getpid(), born=born(os.getpid()), runs=True, at=now))
        return True


def run(a):
    cpu, gb = capacity()
    if a.now:
        if a.cpu > cpu or a.mem > gb or not admit(a, os.getppid()):
            return 75
    else:
        if a.mem > gb:
            print(f"res: {a.mem} GB is more than this machine's {gb}", file=sys.stderr)
            return 2
        a.cpu = min(a.cpu, cpu)
        while not admit(a, os.getpid()):
            time.sleep(2)
    me = os.getpid()
    try:
        p = subprocess.Popen(a.command, start_new_session=True)
    except OSError as e:
        print(f"res: {e}", file=sys.stderr)
        return 127

    def forward(sig, _):
        with contextlib.suppress(ProcessLookupError):
            os.killpg(p.pid, sig)

    for s in (signal.SIGTERM, signal.SIGINT, signal.SIGHUP):
        signal.signal(s, forward)
    with ledger() as entries:
        for e in entries:
            if e["runs"] and e["pid"] == me:
                e.update(pid=p.pid, born=born(p.pid))
    rc = p.wait()
    return rc if rc >= 0 else 128 - rc


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = ap.add_subparsers(dest="what", required=True)
    sub.add_parser("ls")
    r = sub.add_parser("run")
    r.add_argument("--now", action="store_true")
    r.add_argument("--first", action="store_true")
    for n, d in (("--cpu", 1), ("--mem", 1), ("--minutes", 0)):
        r.add_argument(n, type=int, default=d)
    r.add_argument("--name", default="")
    r.add_argument("command", nargs=argparse.REMAINDER)
    a = ap.parse_args()
    if a.what == "ls":
        return ls()
    a.command = a.command[1:] if a.command[:1] == ["--"] else a.command
    if not a.command:
        r.error("no command")
    a.name = a.name or " ".join(a.command)[:80]
    return run(a)


if __name__ == "__main__":
    sys.exit(main())
