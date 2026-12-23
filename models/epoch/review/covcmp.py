"""review: covcmp.py BASE TIP: the last coverage of two TLC runs: per step of Next, how many times each was taken."""
import re,sys
def last(f):
    t=open(f).read(); t=t[t.rindex('The coverage statistics'):]
    out=[]
    for m in re.finditer(r'^<(\w+) line .*?>: (\d+):(\d+)$',t,re.M): out.append((m[1],int(m[3])))
    return out,re.findall(r'(\d+) states generated, (\d+) distinct states found, 0 left|(\d+) states generated, (\d+) distinct',open(f).read())[-1]
(a,x),(b,y)=last(sys.argv[1]),last(sys.argv[2])
print('states',x,y); 
# the parent names Recover and FullLate as steps of their own, so steps are matched by order among those taken, a sum where one is split
from collections import Counter
A,B=Counter(j for _,j in a if j),Counter(j for _,j in b if j)
print('taken, base:',[c for _,c in a if c]); print('taken, tip: ',[c for _,c in b if c]); print('counts of base alone:',list((A-B).elements()),'of tip alone:',list((B-A).elements()))
