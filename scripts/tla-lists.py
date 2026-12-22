#!/usr/bin/env python3
"""Refuses a TLA+ bulleted list out of line, in the .tla files given, or in every tracked one but third_party's.

    scripts/tla-lists.py [file.tla ...] | --selftest

TLA+ reads a list by its bullets' column. One a column off ends the list or falls inside the bullet above, and joins as
an infix operator: /\\ A, then /\\ B => C a column left, is (A /\\ B) => C, a rule that may check nothing (#375). So a
/\\ or \\/ that starts a line and that no list takes is refused where it ends a list, where it stands a column or two
right of a list's bullets, left of their text, and where a => follows it, which takes all that stands before it too.
Any other is a line wrapped at an infix operator, and passes.
"""
import re
import subprocess
import sys

TOKEN = re.compile(r'"(?:\\.|[^"\\\n])*"|\\\*[^\n]*|\(\*|/\\|\\/|\\[A-Za-z]+|<<|>>|\[\]|<>|<=>|=>|~>|==|\w+|[^\s\w]')
COMMENT = re.compile(r"\(\*|\*\)")
OPENS = {"(", "[", "{", "<<", "LET", "IF"}
CLOSES = {")", "]", "}", ">>", "IN", "THEN", "ELSE"}
# A word after which an expression starts, so that a bullet opens a list.
PREFIX = {"LET", "IN", "IF", "THEN", "ELSE", "CASE", "OTHER", "DOMAIN", "ENABLED", "UNCHANGED", "SUBSET", "UNION",
          "ASSUME", "ASSUMPTION", "AXIOM", "THEOREM", "EXCEPT"}


def tokens(src):
    at = 0
    while m := TOKEN.search(src, at):
        at = m.end()
        if m.group() == "(*":
            depth = 1
            while depth and (c := COMMENT.search(src, at)):
                depth += 1 if c.group() == "(*" else -1
                at = c.end()
            if depth:
                return
        elif not m.group().startswith("\\*"):
            yield m.group(), m.start()


def ends_expression(token):
    return token not in PREFIX and (token in {")", "]", "}", ">>", "@", "'"} or token[0] == '"' or re.match(r"\w", token) is not None)


def misaligned(src):
    """The lines whose first bullet is out of line."""
    bad, stack, last, line_of_last, wrapped = set(), [], "==", -1, None  # stack: a list's (column, operator), or None for an open bracket
    # wrapped: the last line that starts with an infix bullet, and the height of the stack there.
    for token, pos in tokens(src):
        start = src.rfind("\n", 0, pos) + 1
        col, first = pos - start, start != line_of_last
        line_of_last = start
        bullet = token in ("/\\", "\\/")
        ended = False
        while stack and stack[-1] and (col < stack[-1][0] or col == stack[-1][0] and token != stack[-1][1]):
            stack.pop()
            ended = True
        if bullet and stack and stack[-1] == (col, token):
            if wrapped and len(stack) <= wrapped[1]:
                wrapped = None
        elif bullet and not ends_expression(last):
            stack.append((col, token))
        elif bullet and first:
            line = src.count("\n", 0, pos) + 1
            if ended or stack and stack[-1] and col < stack[-1][0] + 3:
                bad.add(line)
            wrapped = (line, len(stack))
        if token in CLOSES:
            while stack and stack.pop():
                pass
        if token == "==" or wrapped and len(stack) < wrapped[1]:
            wrapped = None
        if wrapped and token in ("=>", "<=>", "~>") and len(stack) == wrapped[1]:
            bad.add(wrapped[0])
        if token in OPENS or token == "THEN":
            stack.append(None)
        last = token
    return sorted(bad)


def selftest():
    good = r"""
A == /\ x = 1 /\ y = 2 \* /\ a comment
     /\ \/ a
        \/ b => /\ c
                /\ d
     /\ \E e \in S : /\ e # 0
                     /\ e # 1 (* /\ one
  /\ more *)
     /\ LET k == /\ p
                 /\ q
            j == 1
        IN /\ k
           /\ IF /\ p
                 /\ q
              THEN \/ p
                   \/ q
              ELSE /\ q
     /\ "/\\ \" (*" = s
     /\ {r \in S : /\ r.a
                   /\ r.b} = {}
     /\ [][/\ p
           /\ q]_vars
     /\ z' = [z EXCEPT ![1] = /\ p
                              /\ q]
     /\ r[<<1, 2>>]
B ==
  /\ a
  /\ f(/\ b
       /\ c)
  /\ CASE a -> /\ b
               /\ c
       [] OTHER -> /\ c
                   /\ d
  /\ \A n \in N :
       \/ b
       \/ c
C == a /\ b /\ (c => d)
       /\ (d => e)
D == /\ \E n \in N : P(n) \/ Q(n)
                      \/ R(n)
     /\ a => b
"""
    if misaligned(good):
        return f"refuses lists in line, at {misaligned(good)}"
    bad = {
        "#375, the bullets a column left": "A == {e \\in S : /\\ a\n             /\\ b\n             /\\ F => c}\n",
        "a bullet a column right": "A == /\\ a\n      /\\ b\n",
        "under another operator": "A == /\\ a\n     \\/ b\n",
        "after a bracket closed": "A == /\\ f(/\\ a\n          /\\ b)\n       /\\ c\n",
        "a => after an infix operator that starts a line": "A == a\n  /\\ b => c\n",
        "inside IN": "A == LET k == 1\n     IN /\\ k\n       /\\ b\n",
        "after THEN's list": "A == IF a THEN /\\ b\n               /\\ c\n              /\\ d\n     ELSE e\n",
    }
    for name, src in bad.items():
        if not misaligned(src):
            return f"passes {name}"
    return None


def main(args):
    if args == ["--selftest"]:
        if err := selftest():
            sys.exit(f"tla-lists: the selftest: it {err}")
        return
    files = args or subprocess.run(["git", "ls-files", "*.tla", ":!:third_party/**"], capture_output=True, text=True, check=True).stdout.split()
    if not files:
        sys.exit("tla-lists: no .tla file")
    failed = False
    for f in files:
        with open(f, encoding="utf-8") as r:
            src = r.read()
        for n in misaligned(src):
            print(f"{f}:{n}: this bullet is out of line, so TLA+ reads it as an infix operator: {src.splitlines()[n - 1].strip()}", file=sys.stderr)
            failed = True
    sys.exit(failed)


main(sys.argv[1:])
