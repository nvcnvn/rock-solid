#!/usr/bin/env python3
"""install.py: points this Mac at the main checkout's scripts/dev: the old paths in the state folder and the LaunchAgents.
  install.py --out DIR         writes what the two below would put in place under DIR, and says how the agents differ from the loaded ones
  install.py wrappers          replaces each old script in the state folder by a two-line one that runs the main checkout's; the old ones are
                               kept in scripts-old/ there. A script already running keeps its old copy. Refuses until the main checkout has them all.
  install.py agents [NAME...]  writes and reloads each LaunchAgent (default: all) that differs from its file in ~/Library/LaunchAgents or that
                               launchd has not loaded; the old file is kept in scripts-old/ too. One that is the same and loaded is left running.
README.md has the way back."""
import os, plistlib, shlex, shutil, subprocess, sys, time

from machines import refuse_on_cloud

DEV = os.path.dirname(os.path.abspath(__file__))
ENV = dict(l.split("=", 1) for l in subprocess.run([os.path.join(DEV, "env.sh")], capture_output=True, text=True,
                                                   check=True).stdout.splitlines())
refuse_on_cloud(ENV)
HOME, MAIN, STATE = os.path.expanduser("~"), ENV["main"], ENV["state"]
TOOLS, AGENTS, OLD = f"{MAIN}/scripts/dev", f"{HOME}/Library/LaunchAgents", f"{STATE}/scripts-old"
BREW = "/opt/homebrew/bin:/usr/bin:/bin"

# Old path under the state folder -> the main checkout's script.
WRAPPERS = {f: f"{TOOLS}/{f}" for f in ("boxrun.sh tryrun.sh deeprun.sh ghrun.sh cancel.sh testsum.sh pregate.sh loops.sh night-dispatch.sh "
                                        "rs-ci.sh rs-test.sh ci-supply.py report.py waits.py").split()}
WRAPPERS |= {f"pipeline/{f}": f"{TOOLS}/{f}" for f in ("health.py", "preempt.py", "preempt-loop.sh")}
WRAPPERS |= {"coord-landafter3.sh": f"{TOOLS}/land-after.sh", "mac-runners.sh": f"{MAIN}/scripts/mac-runners.sh", "tools/lanes.py": f"{TOOLS}/lane.py"}


def wrapper(old, script):
    if script.endswith(".py"):
        return f"#!/usr/bin/env python3\nimport os, sys; os.execv(sys.executable, [sys.executable, {script!r}] + sys.argv[1:])\n"
    run = "." if old == "ghrun.sh" else "exec"  # ghrun.sh is sourced
    return f'#!/bin/bash\n{run} {shlex.quote(script)} "$@"\n'


def agents():
    def log(name):
        return {"StandardOutPath": f"{HOME}/Library/Logs/{name}.log", "StandardErrorPath": f"{HOME}/Library/Logs/{name}.log"}

    def path(p):
        return {"EnvironmentVariables": {"PATH": p}}

    wide, system = f"{HOME}/.claude/bin:{BREW}:/usr/sbin:/sbin", f"{BREW}:/usr/sbin:/sbin"
    loop = {"ExitTimeOut": 60, "KeepAlive": True, "RunAtLoad": True, "ThrottleInterval": 60, "WorkingDirectory": MAIN,
            "SoftResourceLimits": {"NumberOfFiles": 65536}}
    fleet = f"{HOME}/.cache/rock-solid/fleet"
    a = {
        # The seed fleet's loop (scripts/fleet.sh, tools/fleet): the binary fleet.sh last built.
        "fleet": {"ProgramArguments": [f"{fleet}/fleet", "run", "-dir", fleet, "-repo", MAIN, "-minutes", "15", "-ref", "origin/main"],
                  "EnvironmentVariables": {"GOCACHE": f"{fleet}/go-build", "GOMODCACHE": f"{fleet}/go-mod", "GOPATH": f"{fleet}/go", "PATH": wide,
                                           **({"FLEET_SSH_KEY": ENV["key"]} if ENV["key"] else {})},
                  "StandardOutPath": f"{fleet}/log", "StandardErrorPath": f"{fleet}/log", **loop},
        "preempt": {"ProgramArguments": ["/bin/bash", f"{TOOLS}/preempt-loop.sh", "--act"], **path(wide),
                    "StandardOutPath": f"{STATE}/runs/preempt-loop.out", "StandardErrorPath": f"{STATE}/runs/preempt-loop.out", **loop},
        "night-dispatch": {"ProgramArguments": ["/bin/bash", f"{TOOLS}/night-dispatch.sh"], **path(BREW), "StartInterval": 600,
                           "RunAtLoad": True, "StandardErrorPath": f"{HOME}/Library/Logs/rs-night-dispatch.err"},
        "health": {"ProgramArguments": ["/opt/homebrew/bin/python3", f"{TOOLS}/health.py", "--hours", "6"], **path(BREW),
                   "StartCalendarInterval": [{"Hour": h, "Minute": 43} for h in (1, 7, 13, 19)], **log("rs-health")},
        "flow": {"ProgramArguments": ["/opt/homebrew/bin/python3", f"{TOOLS}/flow.py"], **path(BREW),
                 "StartCalendarInterval": {"Hour": 20, "Minute": 0}, "StandardOutPath": f"{STATE}/runs/flow-daily.log", "StandardErrorPath": f"{STATE}/runs/flow-daily.log"},
        # rs-ci.sh says what its two do.
        "rs-ci": {"ProgramArguments": ["/bin/bash", f"{TOOLS}/rs-ci.sh", "tick"], **path(system), "RunAtLoad": True,
                  "StartInterval": 60, "AbandonProcessGroup": True, "ProcessType": "Background", **log("rs-ci")},
        "rs-ci-res": {"ProgramArguments": ["/bin/bash", f"{TOOLS}/rs-ci.sh", "book"], **path(system),
                      "Sockets": {"Listeners": {"SockNodeName": "127.0.0.1", "SockServiceName": "7417"}}, "inetdCompatibility": {"Wait": False}},
    }
    return {n: {"Label": f"dev.rock-solid.{n}", **p} for n, p in a.items()}


def place(path, data, mode):
    """Writes path by a rename, so a process reading the old file keeps it."""
    os.makedirs(os.path.dirname(path), exist_ok=True)
    with open(path + ".new", "wb") as f:
        f.write(data)
    os.chmod(path + ".new", mode)
    os.replace(path + ".new", path)


def keep(path, name):
    """Keeps the file at path as scripts-old/name, unless an earlier run did."""
    if os.path.exists(path) and not os.path.exists(f"{OLD}/{name}"):
        os.makedirs(os.path.dirname(f"{OLD}/{name}"), exist_ok=True)
        shutil.copy2(path, f"{OLD}/{name}.new")
        os.replace(f"{OLD}/{name}.new", f"{OLD}/{name}")


def wrappers(out=None):
    missing = [s for s in WRAPPERS.values() if not os.access(s, os.X_OK)]
    if missing and not out:
        sys.exit("install: the main checkout does not have these yet, nothing changed:\n  " + "\n  ".join(missing))
    for old, script in WRAPPERS.items():
        if not out:
            keep(f"{STATE}/{old}", old)
        place(f"{out or STATE}/{old}", wrapper(old, script).encode(), 0o755)
    print(f"install: {len(WRAPPERS)} wrappers in {out or STATE}")


def launchctl(*args):
    return subprocess.run(["launchctl", *args], capture_output=True).returncode == 0


def loaded(label):
    return launchctl("print", f"gui/{os.getuid()}/{label}")


def load(label, path, data):
    """Unloads the agent before it writes the file, so that one cut short at any step is found differing or not loaded by the next."""
    domain = f"gui/{os.getuid()}"
    launchctl("bootout", f"{domain}/{label}")
    for _ in range(12):  # bootout returns while the job may still be exiting
        if not loaded(label):
            break
        time.sleep(5)
    else:
        sys.exit(f"install: {label} did not unload: launchctl bootout {domain}/{label}")
    place(path, data, 0o644)
    for _ in range(12):
        if launchctl("bootstrap", domain, path):
            return
        time.sleep(5)
    sys.exit(f"install: {label} did not load: launchctl bootstrap {domain} {path}")


def install_agents(names, out=None):
    defs = agents()
    if set(names) - set(defs):
        sys.exit(f"install: no agent {' '.join(set(names) - set(defs))}: {' '.join(defs)}")
    for n in names or defs:
        new, path = defs[n], f"{AGENTS}/dev.rock-solid.{n}.plist"
        try:
            with open(path, "rb") as f:
                live = plistlib.load(f)
        except OSError:
            live = {}
        diff = sorted(k for k in {*new, *live} if new.get(k) != live.get(k))
        idle = not out and not loaded(new["Label"])
        print(f"install: {n}: " + (f"differs in {', '.join(diff)}" if diff else "the same") + (", not loaded" if idle else ""))
        if out:
            place(f"{out}/dev.rock-solid.{n}.plist", plistlib.dumps(new), 0o644)
        elif diff or idle:
            script = new["ProgramArguments"][1]
            if script.startswith(TOOLS) and not os.path.exists(script):
                sys.exit(f"install: the main checkout has no {script} yet")
            keep(path, f"LaunchAgents/dev.rock-solid.{n}.plist")
            load(new["Label"], path, plistlib.dumps(new))


if __name__ == "__main__":
    a = sys.argv[1:]
    if len(a) == 2 and a[0] == "--out":
        wrappers(f"{a[1]}/state")
        install_agents([], f"{a[1]}/LaunchAgents")
    elif a == ["wrappers"]:
        wrappers()
    elif a[:1] == ["agents"]:
        install_agents(a[1:])
    else:
        sys.exit(__doc__)
