#!/usr/bin/env python3
"""next-actions.py <model>: the actions of models/<model>/<model>.tla's Next, one a line."""
import re
import sys


def actions(model):
    s = re.sub(r"\\\*.*", "", open(f"models/{model}/{model}.tla").read())
    ops = {m[1]: (m[2], m[3]) for m in re.finditer(r"(?ms)^(\w+)(\([^)\n]*\))? ==(.*?)(?=^\w+(?:\([^)\n]*\))? ==|^---|^===|\Z)", s)}
    defs = {n: b for n, (_, b) in ops.items()}
    calls = lambda b: list(dict.fromkeys(w for w in re.findall(r"\b[A-Za-z]\w*", b) if w in defs))
    # An action says what it leaves unchanged, itself or in one it calls; a condition on the next state does not.
    acts = {n for n, b in defs.items() if "UNCHANGED" in b}
    while more := {n for n in defs if n not in acts and acts & set(calls(defs[n]))}:
        acts |= more
    out, seen = [], set()
    def go(n):
        if n in seen:
            return
        seen.add(n)
        subs = [w for w in calls(defs[n]) if w in acts]
        # A definition that chooses among actions, whatever it adds to each, is no action of its own, nor one that
        # only guards such a choice.
        branches = [b for b in defs[n].split("\\/") if acts & set(calls(b))]
        guard = len(subs) == 1 and "UNCHANGED" not in defs[n] and not (ops[n][0] or ops[subs[0]][0])
        if n == "Next" or len(subs) > 1 and len(branches) > 1 or guard:
            for w in subs:
                go(w)
        else:
            out.append(n)
    go("Next")
    return out

if __name__ == "__main__":
    print("\n".join(actions(sys.argv[1])))
