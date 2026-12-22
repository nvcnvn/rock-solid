"""The list of machines (the file machines) as env.sh prints it, for the Python tools."""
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
