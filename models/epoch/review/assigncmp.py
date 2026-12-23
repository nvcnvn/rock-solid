"""review: assigncmp.py BASE.txt BASE.tla TIP.txt TIP.tla: how often TLC assigned each primed variable, matched by its line's
text: the count of every step's effects, whichever step of Next holds them."""
import re,sys
from collections import Counter
def last(f,src):
    s=open(src).read().split('\n'); t=open(f).read(); t=t[t.rindex('The coverage statistics'):]; c=Counter()
    for m in re.finditer(r'^\s*\|*line (\d+), col (\d+) to line (\d+), col (\d+) of module epoch: (\d+)',t,re.M):
        l,a,l2,b,n=map(int,m.groups()); x=s[l-1][a-1:]
        if re.match(r"\w+' (=|\\in)",x): c[x]+=n
    return c
A,B=last(*sys.argv[1:3]),last(*sys.argv[3:5])
print(len(A),'assignments, taken',sum(1 for v in A.values() if v),'; differing:',[(k,A[k],B[k]) for k in set(A)|set(B) if A[k]!=B[k]])
for k in sys.argv[5:]: print([(x,A[x]) for x in A if k in x])
