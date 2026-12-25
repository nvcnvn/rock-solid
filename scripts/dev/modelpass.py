"""The ci and negative model configurations a change affects that the gate would still have to check, for lane.py."""
import json, os, subprocess, tempfile


class Unknown(Exception):
    """GitHub does not say which passes it holds, or the tree at the commit has no plan."""


def sh(*a, **k):
    p = subprocess.run(a, capture_output=True, text=True, stdin=subprocess.DEVNULL, timeout=600, **k)
    if p.returncode:
        raise Unknown(f"{a[0]}: {(p.stderr or p.stdout).strip()[:300]}")
    return p.stdout


def unchecked(main, repo, tip, files):
    """unchecked returns, for the tree at tip, the configurations whose check reads one of files and that have no pass the gate's plan would skip
    on: one cached at GitHub under the hash of all their check reads. The tree's own gate-plan.sh and models.sh say both."""
    # gate-plan.sh takes a refused list of passes for an empty one: the gate then only checks more.
    sh("gh", "cache", "list", "--repo", repo, "--key", "models-ci-", "--limit", "1", "--json", "key")
    with tempfile.TemporaryDirectory() as d:
        # macOS's tar ends at the archive's end mark: a git still writing its padding then dies of SIGPIPE, so the rest is read too.
        sh("bash", "-o", "pipefail", "-c", 'git -C "$1" archive "$2" models scripts | { tar -x -C "$3" && cat >/dev/null; }', "_", main, tip, d)
        env = os.environ | {"EVENT": "pull_request", "CODE": "false", "GH_REPO": repo, "GITHUB_STEP_SUMMARY": "/dev/null",
                            "GIT_DIR": sh("git", "-C", main, "rev-parse", "--absolute-git-dir").strip()}
        for k in ("RECHECK", "SEEDS", "CONFORM", "TESTS"):
            env.pop(k, None)
        left = [c for j in json.loads(sh(f"{d}/scripts/gate-plan.sh", cwd=d, env=env)) for c in j["configs"].split()]
        models = {f.split("/")[1] for f in files if f.startswith("models/")}
        if "scripts/models.sh" not in files:
            left = [c for c in left if c.split("/")[0] in models]
            reads, out = set(), []
            for l in sh(f"{d}/scripts/models.sh", "deps", *left, cwd=d).splitlines() if left else []:
                reads.add(l)
                if l.endswith(".cfg"):  # the last line of each
                    out += [l.removeprefix("models/")] if reads & set(files) else []
                    reads = set()
            left = out
        return sorted(left)
