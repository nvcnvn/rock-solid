#!/usr/bin/env python3
"""doc-checks.py [--selftest]: a link of our Markdown that leads to no file or heading, a page of docs/design or docs/checklist that
its index does not list, an entry of docs/tech-debts.md without its three lines, and a script of scripts/dev its README does not name. lint runs it."""
import os, re, subprocess, sys, tempfile

OTHERS = re.compile(r"(third_party|spikes|studies|blogs)/")
INDEXED = ("docs/design", "docs/checklist")
DEBT = ("**Where:**", "**Why:**", "**Remove when:**")


def slug(heading):
    """slug is GitHub's anchor of a heading."""
    text = re.sub(r"[*`]", "", re.sub(r"\[([^]]*)\]\([^)]*\)", r"\1", heading)).strip().lower()
    return re.sub(r"[^\w\- ]", "", text).replace(" ", "-")


def check(top):
    def prose(path):
        if path not in texts:
            with open(os.path.join(top, path), errors="replace") as f:
                texts[path] = re.sub(r"^\s*(```+).*?^\s*\1`*\s*$", "", f.read(), flags=re.S | re.M)
        return texts[path]

    def anchors(path):
        if path not in known:
            seen, known[path] = {}, set(re.findall(r'(?:id|name)="([^"]+)"', prose(path)))
            for h in re.findall(r"^#+ (.*)$", prose(path), re.M):
                s = slug(h)
                known[path].add(f"{s}-{seen[s]}" if s in seen else s)
                seen[s] = seen.get(s, 0) + 1
        return known[path]

    texts, known, wrong = {}, {}, []
    files = subprocess.run(["git", "-C", top, "ls-files", "-co", "--exclude-standard"], capture_output=True, text=True, check=True).stdout.splitlines()
    files = [f for f in files if os.path.exists(os.path.join(top, f))]
    pages = [f for f in files if f.endswith(".md") and not OTHERS.match(f)]
    for page in pages:
        for link in re.findall(r"\]\(([^)\s]+)\)", re.sub(r"`[^`\n]*`", "", prose(page))):
            if re.match(r"[a-z]+:|/", link):
                continue
            path, _, anchor = link.partition("#")
            to = os.path.normpath(os.path.join(os.path.dirname(page), path)) if path else page
            if not os.path.exists(os.path.join(top, to)):
                wrong.append(f"{page}: the link {link} leads to no file")
            elif anchor and to.endswith(".md") and anchor not in anchors(to):
                wrong.append(f"{page}: {to} has no heading for the link {link}; its anchors are its headings in lower case, a - for each space, no punctuation")
    for page in pages:
        folder, name = os.path.split(page)
        if folder in INDEXED and name != "README.md" and f"]({name}" not in prose(f"{folder}/README.md"):
            wrong.append(f"{page}: not in {folder}/README.md, which lists every page: add its row")
    if "docs/tech-debts.md" in pages:
        for entry in prose("docs/tech-debts.md").split("\n## ")[1:]:
            lacks = [d for d in DEBT if d not in entry]
            if lacks:
                wrong.append(f"docs/tech-debts.md: the entry \"{entry.splitlines()[0]}\" lacks {', '.join(lacks)}; the last is a condition one can check")
    tools = [os.path.basename(f) for f in files if re.fullmatch(r"scripts/dev/[\w-]+\.(sh|py)", f) and not re.search(r"-(selftest|testbed)\.sh$", f)]
    for t in tools:
        if f"`{t}`" not in prose("scripts/dev/README.md"):
            wrong.append(f"scripts/dev/{t}: no row in scripts/dev/README.md: add one, what it is for in a line")
    return wrong


def selftest():
    with tempfile.TemporaryDirectory() as top:
        subprocess.run(["git", "init", "-q", top], check=True)
        for path, text in {
            "docs/design/README.md": "[a](a.md#it-s) [b](a.md#a-b) [c](gone.md) `[d](gone.md)`\n```\n[e](gone.md)\n```\n[f](https://x.y/z)\n",
            "docs/design/a.md": "# It's `so`: [A](x:y) *B*\n## A  b\n## Twice\n## Twice\n[up](#twice-1) [no](#twice-2) [it](#its-so-a-b)\n",
            "docs/design/b.md": "new\n", "spikes/s.md": "[x](gone.md)\n",
            "docs/tech-debts.md": "# Debts\n\n## One\n- **Where:** a\n- **Why:** b\n- **Remove when:** c\n\n## Two\n- **Where:** a\n- **Why:** b\n",
            "scripts/dev/README.md": "| `a.sh` | it |\n", "scripts/dev/a.sh": "", "scripts/dev/a-selftest.sh": "", "scripts/dev/b.py": "",
        }.items():
            os.makedirs(os.path.dirname(f"{top}/{path}"), exist_ok=True)
            with open(f"{top}/{path}", "w") as f:
                f.write(text)
        got = sorted(" ".join(re.findall(r'^\S+:|link [^\s;]+|"\w+"', w)) for w in check(top))
        want = sorted(["docs/design/README.md: link a.md#it-s", "docs/design/README.md: link a.md#a-b", "docs/design/README.md: link gone.md",
                       "docs/design/a.md: link #twice-2", "docs/design/b.md:", 'docs/tech-debts.md: "Two"', "scripts/dev/b.py:"])
        assert got == want, f"got {got}\nwant {want}"


if __name__ == "__main__":
    selftest()
    if sys.argv[1:] != ["--selftest"]:
        found = check(subprocess.run(["git", "rev-parse", "--show-toplevel"], capture_output=True, text=True, check=True).stdout.strip())
        if found:
            sys.exit("\n".join(found))
