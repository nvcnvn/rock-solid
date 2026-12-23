"""review: the restart split of ci-restarts-at1 to -at3, before and after, over every order of the three things the
split looks at: a step of the plan (ReplicaThenMaint has two changes), one restart of node 1, 2 or 3 (one fault at
most), and the first version ordered, in the interval of the plan step it comes at or an earlier one. Each history is
tested against each configuration's step filter, transcribed from epoch_split.tla and epoch_restarts.tla."""
from itertools import product
def histories(changes, nodes):
    out = {()}
    todo = [((), 1, False, False)]
    while todo:
        h, step, restarted, ordered = todo.pop()
        nxt = []
        if step <= changes: nxt.append((h + (("step", step),), step + 1, restarted, ordered))
        if not restarted: nxt += [(h + (("restart", step, n),), step, True, ordered) for n in nodes]
        if not ordered: nxt += [(h + (("order", k),), step, restarted, True) for k in range(1, step + 1)]
        for x in nxt: out.add(x[0]); todo.append(x)
    return out
def passes(h, at=None, lohi=None, nodes=(1, 2, 3), first=None, only=None):
    restarted = False
    for e in h:
        if e[0] == "restart":
            if at and not at(e[1]): return False
            if lohi and not lohi[0] <= e[1] <= lohi[1]: return False
            if e[2] not in nodes: return False
            restarted = True
        if e[0] == "step" and lohi and not (e[1] + 1 <= lohi[1] or restarted): return False
        if e[0] == "order" and first and not first(e[1]): return False
    return True
one = lambda s: s == 1
old = {"at1-maint": dict(at=one, nodes=(2,)), "at1-maint13": dict(at=one, nodes=(1, 3)),
       "at2": dict(lohi=(2, 2), nodes=(1,), first=lambda k: k <= 1), "at2-later": dict(lohi=(2, 2), nodes=(1,), first=lambda k: k > 1),
       "at2-maint": dict(at=lambda s: s == 2, nodes=(2,)), "at2-maint3": dict(at=lambda s: s == 2, nodes=(3,)),
       "at3": dict(at=lambda s: s >= 3)}
new = {"at1": dict(at=one), "at2": dict(lohi=(2, 2), nodes=(1,)), "at2-maint": dict(lohi=(2, 2), nodes=(2, 3)), "at3": dict(lohi=(3, 3))}
H = histories(2, (1, 2, 3))
O = {h for h in H if any(passes(h, **f) for f in old.values())}; N = {h for h in H if any(passes(h, **f) for f in new.values())}
print("ReplicaThenMaint:", len(H), "histories; in the old", len(O), "in the new", len(N), "lost", len(O - N), "in none of the new", len(H - N))
for drop in new:
    left = {h for h in H if any(passes(h, **f) for k, f in new.items() if k != drop)}
    print("  without", drop, "lost", len(O - left))
for name, nodes in (("Restarted", (1, 2, 3)), ("Reformatted, no restart", ())):
    c = 0 if name == "Restarted" else 1
    H = histories(c, nodes); print(name + ":", len(H), "histories, not in the new at1:", sum(not passes(h, at=one) for h in H))
