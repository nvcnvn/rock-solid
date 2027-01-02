#!/usr/bin/env python3
"""mutants.py [-j N] [--box] FILE [NAME...] -- TEST COMMAND...: which of the planted changes of FILE the tests catch.
  scripts/dev/mutants.py /tmp/m.txt -- go test -count=1 -run 'TestA|TestB' ./internal/meta
FILE is a Python list of (name, path, old text, new text), with more triples of path, old and new for a change of several places:
  [("no-lease", "internal/meta/a.go", "if lease.Over(now) {", "if false {"),
   ("any-mode", "internal/meta/b.go", '''case m == Shared:
		return''', '''case true:
		return''')]
Each old text occurs once in its file, or nothing runs; NAMEs run those alone. The command runs first on the code as it is, and must pass there, then once a
mutant, N (default 2) side by side, by go's -overlay: no file of the worktree changes, but don't edit them meanwhile. Any command that builds with go will do,
scripts/seeds.sh too. Verdicts: KILLED with the tests that failed, SURVIVED, HANGS (past 5 times the unchanged run, at least 2 minutes), and NOT BUILT,
which says nothing of the tests. Exit 0 when all are killed or hang, 1 when one survived, 2 on an error. It books 2 cpu and 3 GB a mutant run at once in
the machine's ledger; --box runs it all through boxrun.sh instead, on the committed HEAD; FILE need not be committed."""
import argparse, ast, base64, concurrent.futures, json, os, re, signal, subprocess, sys, tempfile, time, zlib

import testfail

HERE = os.path.dirname(os.path.realpath(__file__))
CPU, GB = 2, 3  # of one run
children = set()


def die(text):
    print(f"mutants: {text}", file=sys.stderr)
    sys.exit(2)


def load(text, names, top):
    """load is the mutants of FILE's text: (name, {absolute path: new content})."""
    try:
        rows = ast.literal_eval(text.strip())
        assert isinstance(rows, (list, tuple)) and rows, "FILE is not a list"
        for r in rows:
            assert isinstance(r, (list, tuple)) and len(r) >= 4 and len(r) % 3 == 1 and all(isinstance(x, str) for x in r), f"not (name, path, old, new): {str(r)[:80]}"
    except (SyntaxError, ValueError, AssertionError) as e:
        die(e)
    wrong = [f"no mutant {n}" for n in names if n not in [r[0] for r in rows]]
    wrong += [f"two mutants {n}" for n in {r[0] for r in rows} if sum(r[0] == n for r in rows) > 1]
    out, listed = [], {}
    for name, *edits in rows:
        if names and name not in names:
            continue
        files = {}
        for path, old, new in zip(edits[::3], edits[1::3], edits[2::3]):
            full = os.path.realpath(os.path.join(top, path))
            if not os.path.isfile(full) or not full.endswith(".go"):
                wrong.append(f"{name}: {path} is no Go file of {top}")
                continue
            folder = os.path.dirname(full)
            if folder not in listed:
                kinds = "GoFiles CgoFiles TestGoFiles XTestGoFiles".split()
                form = "".join("{{range .%s}}{{.}} {{end}}" % k for k in kinds)
                listed[folder] = subprocess.run(["go", "list", "-e", "-f", form, "."], cwd=folder, env={**os.environ, "PWD": folder}, capture_output=True, text=True).stdout.split()
            if os.path.basename(full) not in listed[folder]:
                wrong.append(f"{name}: {path} is not built on this machine: try --box")
            src = files.get(full) or open(full).read()
            if src.count(old) != 1 or not old:
                wrong.append(f"{name}: the old text occurs {src.count(old)} times in {path}")
            elif old == new:
                wrong.append(f"{name}: changes nothing")
            files[full] = src.replace(old, new, 1)
        out.append((name, files))
    if wrong:
        die("nothing run:\n  " + "\n  ".join(wrong))
    return out


def run(command, overlay, limit):
    """run is the command's exit code (None past limit), its output's lines and its seconds."""
    env = {**os.environ, "GOMAXPROCS": str(CPU), "JOBS": str(CPU), "GOMEMLIMIT": "2GiB", "PWD": os.getcwd()}
    if overlay:
        env["GOFLAGS"] = f"{env.get('GOFLAGS', '')} -overlay={overlay}".strip()
    began = time.time()
    with tempfile.TemporaryFile("w+", errors="replace") as log:
        p = subprocess.Popen(command, env=env, stdin=subprocess.DEVNULL, stdout=log, stderr=subprocess.STDOUT, start_new_session=True)
        children.add(p.pid)
        try:
            rc = p.wait(limit)
        except subprocess.TimeoutExpired:
            os.killpg(p.pid, signal.SIGKILL)
            p.wait()
            rc = None
        children.discard(p.pid)
        log.seek(0)
        return rc, log.read().splitlines(), time.time() - began


def verdict(rc, lines):
    """verdict is a mutant's, with what to say of it."""
    if rc is None:
        return "HANGS", ""
    if rc == 0:
        return "SURVIVED", ""
    fails = testfail.failures(lines)
    built = [f for f in fails if f.name.startswith("build of ")]
    tests = list(dict.fromkeys(f.name for f in fails if f not in built and f.name != "TLC"))
    if built or not tests or any(re.search(r"\[(build|setup) failed\]", x) for x in lines):
        said = built[0].said if built else [x.strip() for x in lines if x.strip()][-3:]
        return ("NOT BUILT" if built else "NO VERDICT"), " | ".join(said)[:400]
    return "KILLED", ", ".join(tests[:4]) + (f" and {len(tests) - 4} more" if len(tests) > 4 else "")


def main():
    if "--" not in sys.argv:
        print(__doc__)
        sys.exit(0 if {"-h", "--help"} & set(sys.argv) else 2)
    at = sys.argv.index("--")
    command = sys.argv[at + 1:]
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("-j", type=int, default=2)
    p.add_argument("--box", action="store_true")
    p.add_argument("file")
    p.add_argument("names", nargs="*")
    a = p.parse_args(sys.argv[1:at])
    if not command or a.j < 1:
        die("no test command" if not command else "-j is 1 or more")
    packed = a.file.startswith("z:")  # FILE itself, as --box sends it
    try:
        text = zlib.decompress(base64.urlsafe_b64decode(a.file[2:])).decode() if packed else open(a.file).read()
    except OSError as e:
        die(e)
    os.chdir(os.path.realpath("."))  # go knows a file of the overlay by its real path alone
    top = subprocess.run(["git", "rev-parse", "--show-toplevel"], capture_output=True, text=True).stdout.strip() or die("not in a git worktree")
    top = os.path.realpath(top)
    if a.box:
        os.chdir(top)
        sent = "z:" + base64.urlsafe_b64encode(zlib.compress(text.encode(), 9)).decode()
        os.environ["BOXRUN_CPU"] = str(CPU * a.j)
        os.environ.setdefault("BOXRUN_MEM", str(GB * a.j))
        os.execv(f"{HERE}/boxrun.sh", ["boxrun.sh", "scripts/dev/mutants.py", "-j", str(a.j), sent, *a.names, "--", *command])
    mutants = load(text, a.names, top)
    a.j = min(a.j, len(mutants))
    ledger = os.path.expanduser("~/.claude/bin/res")
    if not packed and not os.environ.get("MUTANTS_BOOKED") and os.access(ledger, os.X_OK):
        os.environ["MUTANTS_BOOKED"] = "1"
        sys.stdout.flush()
        os.execv(ledger, ["res", "run", "--cpu", str(CPU * a.j), "--mem", str(GB * a.j), "--name", f"rock-solid {os.path.basename(top)}: {len(mutants)} mutants", "--", sys.executable, *sys.argv])
    cache = os.path.expanduser("~/.cache/rock-solid/go-build")
    if os.path.isdir(cache):
        os.environ.setdefault("GOCACHE", cache)

    def stop(*_):
        for pid in list(children):
            try:
                os.killpg(pid, signal.SIGKILL)
            except ProcessLookupError:
                pass
        os._exit(130)

    signal.signal(signal.SIGTERM, stop)
    signal.signal(signal.SIGINT, stop)
    rc, lines, took = run(command, None, None)
    if rc or (any("no tests to run" in x for x in lines) and not any(re.match(r"ok\s", x) and "no tests to run" not in x for x in lines)):
        print("\n".join(lines[-20:]))
        die("the unchanged code fails the command: nothing to compare with" if rc else "the command runs no test")
    print(f"unchanged: passes in {took:.0f} s", flush=True)
    limit, seen, wide = max(120, 5 * took), [], max(len(m[0]) for m in mutants)
    with tempfile.TemporaryDirectory() as tmp, concurrent.futures.ThreadPoolExecutor(a.j) as pool:

        def one(i):
            name, files = mutants[i]
            swap = {}
            for k, (path, content) in enumerate(files.items()):
                swap[path] = f"{tmp}/{i}-{k}.go"
                with open(swap[path], "w") as f:
                    f.write(content)
            with open(f"{tmp}/{i}.json", "w") as f:
                json.dump({"Replace": swap}, f)
            rc, lines, took = run(command, f"{tmp}/{i}.json", limit)
            v, said = verdict(rc, lines)
            for path, copy in swap.items():
                said = re.sub(rf"\S*{re.escape(copy[len(os.path.dirname(tmp)):])}", os.path.relpath(path, top), said)  # go may print it relative
            seen.append(v)
            print(f"{name:{wide}}  {v:10}  {took:4.0f} s  {said}".rstrip(), flush=True)

        list(pool.map(one, range(len(mutants))))
    print(f"mutants: {len(seen)}: " + ", ".join(f"{seen.count(v)} {v}" for v in dict.fromkeys(seen)))
    sys.exit(2 if {"NOT BUILT", "NO VERDICT"} & set(seen) else 1 if "SURVIVED" in seen else 0)


if __name__ == "__main__":
    main()
