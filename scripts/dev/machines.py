"""The list of machines (the file machines) as env.sh prints it, for the Python tools."""
import os, re, subprocess
from collections import Counter, namedtuple

# ssh is the command to the machine with its destination, [] when dev-hosts names none or it is the Mac itself.
Machine = namedtuple("Machine", "name reach cpu gb runners ssh")
# boxrun.sh's shared connection (sshcmd): sshd drops new ones at random once ten are being opened.
SHARED = ["-o", "BatchMode=yes", "-o", "ControlMaster=auto", "-o", "ControlPersist=120", "-o", "ControlPath=~/.ssh/boxrun-%C"]


def machines(env):
    """machines returns {name: Machine}, in the list's order, from what env.sh printed."""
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


def free(m):
    """free returns the cpu and GB a machine has for one more boxrun now, by the reckoning boxrun.sh places runs with (dev_room), and that as
    text; its whole size and no text when it has no ledger, None when it does not answer."""
    room = subprocess.run([os.path.join(os.path.dirname(os.path.abspath(__file__)), "env.sh"), "room", m.name], capture_output=True, text=True, check=True).stdout
    try:
        p = subprocess.run(m.ssh[:1] + ["-o", "ConnectTimeout=10"] + m.ssh[1:] + [room + "room"], stdin=subprocess.DEVNULL, capture_output=True, text=True, timeout=40)
    except subprocess.TimeoutExpired:
        return None
    if p.returncode == 255:
        return None
    n = re.search(r"free (-?\d+) cpu (-?\d+) GB", p.stdout)
    return (int(n[1]), int(n[2]), p.stdout.strip()) if n else (m.cpu, m.gb, "")
