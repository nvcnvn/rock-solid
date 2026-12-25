"""The list of machines (the file machines) as env.sh prints it, for the Python tools."""
import os, re, subprocess, sys
from collections import Counter, namedtuple

# ssh is the command to the machine with its destination, [] when dev-hosts names none or it is the Mac itself.
Machine = namedtuple("Machine", "name reach cpu gb runners ssh")
# boxrun.sh's shared connection (sshcmd): sshd drops new ones at random once ten are being opened.
SHARED = ["-o", "BatchMode=yes", "-o", "ControlMaster=auto", "-o", "ControlPersist=120", "-o", "ControlPath=~/.ssh/boxrun-%C"]


# What only the coordinator's Mac does, by script: these commands of it, or all of it. The shell scripts' list is in env.sh.
COORDINATOR = {"ci-supply.py": ("--advice", "--advice-keys"), "lane.py": ("set", "ready", "ship", "batch", "batch-drop", "fetch", "reports", "publish", "restack", "lander", "watch", "listen"),
               **dict.fromkeys(("flow.py", "health.py", "install.py", "next.py", "opscheck.py", "preempt.py", "waits.py"))}


def refuse_on_cloud(env):
    """refuse_on_cloud ends the program that runs, on a cloud session's machine, when it is the coordinator's."""
    name, args = os.path.basename(sys.argv[0]), sys.argv[1:]
    if not env.get("cloud") or name not in COORDINATOR:
        return
    only = COORDINATOR[name]
    if only is None or args[:1] and args[0] in only or args[:1] == ["plan"] and "--go" in args:
        print(f"{' '.join([name] + args[:1] + ['--go'] * ('--go' in args))}: this is for the coordinator, on the Mac, and nothing was done: a cloud session "
              'checks its work and pushes its cloud/ branch (scripts/dev/README.md, "On a cloud machine")', file=sys.stderr)
        sys.exit(2)


def machines(env):
    """machines returns {name: Machine}, in the list's order, from what env.sh printed. Every program that is the coordinator's asks for them
    first, so it is refused here on a cloud machine."""
    refuse_on_cloud(env)
    out = {}
    for k, v in env.items():
        if k.startswith("machine."):
            reach, cpu, gb, runners, *ssh = v.split()
            runners = {l: int(n) for l, n in (r.split("=") for r in runners.split(",") if "=" in r)}
            out[k[8:]] = Machine(k[8:], reach, int(cpu), int(gb), runners, ssh[:1] + SHARED + ssh[1:] if ssh else [])
    return out


def runners(env):
    """runners returns {label: how many} of the GitHub runners on them all."""
    return dict(sum((Counter(m.runners) for m in machines(env).values()), Counter()))


AWAY, REFUSES, NO_LEDGER = "does not answer", "refuses our logins", "has no ledger (~/runs/res)"


def free(m):
    """free returns the cpu and GB a machine has for one more boxrun now, by the reckoning boxrun.sh places runs with (dev_room), and that as
    text; 0, 0 and one of the three above when it cannot say."""
    room = subprocess.run([os.path.join(os.path.dirname(os.path.abspath(__file__)), "env.sh"), "room", m.name], capture_output=True, text=True, check=True).stdout
    try:
        p = subprocess.run(m.ssh[:1] + ["-o", "ConnectTimeout=10"] + m.ssh[1:] + [room + "room"], stdin=subprocess.DEVNULL, capture_output=True, text=True, timeout=40)
    except subprocess.TimeoutExpired:
        return 0, 0, AWAY
    if p.returncode == 255:
        # sshd is there and turns us away: a wrong key, or an address it drops for a while (PerSourcePenalties, MaxStartups).
        return 0, 0, REFUSES if re.search(r"(closed|reset) by|Permission denied|Not allowed at this time|verification failed", p.stderr) else AWAY
    n = re.search(r"free (-?\d+) cpu (-?\d+) GB", p.stdout)
    return (int(n[1]), int(n[2]), p.stdout.strip()) if n else (0, 0, NO_LEDGER)
