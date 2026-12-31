#!/usr/bin/env python3
"""around.py TRACE HITS: for each HIT line, the traced events of its file from 3 ms before its write to the end of its read-back."""
import re,sys
ev=[l.split() for l in open(sys.argv[1]) if l[:1].isdigit() and len(l.split())>3]
ev=[(int(e[0]),e) for e in ev if e[0].isdigit()]; ev.sort(key=lambda x:x[0])
for h in open(sys.argv[2]):
    m=re.search(r'HIT pid (\d+) ino (\d+) .* off (\d+) len (\d+) .*: write ([\d.]+)\.\.([\d.]+) readback \.\.([\d.]+)',h)
    if not m: continue
    pid,ino,off,ln=m.group(1,2,3,4); t0,t1,t2=[int(float(x)*1e9) for x in m.group(5,6,7)]
    print(h.strip()); print(f"  pages {int(off)//4096}..{(int(off)+int(ln)-1)//4096}; times in us from the write's start")
    op={'1':'LOOKUP','3':'GETATTR','15':'READ','16':'WRITE','20':'FSYNC','22':'GETXATTR','31':'SETLK','32':'SETLKW','33':'SETLKW','14':'OPEN'}
    mine={}
    for t,e in ev:
        if t<t0-3_000_000 or t>t2+100_000: continue
        k=e[2]
        if k=='SEND': mine[e[3]]=(e[1],op.get(e[5],e[5]))
        if k in('SEND',) : txt=f"{op.get(e[5],e[5])} #{e[3]}"
        elif k=='END': 
            if e[3] not in mine: continue
            txt=f"answer to {mine[e[3]][1]} #{e[3]} of {mine[e[3]][0]} {' '.join(e[4:])}"
        elif e[3]!=ino: continue
        else: txt=' '.join(e[2:])
        print(f"  {(t-t0)/1000:10.1f} {'writer' if e[1]==pid else e[1]:>8} {txt}")
