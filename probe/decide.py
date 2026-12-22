#!/usr/bin/env python3
# decide.py <model dir> <out dir>: writes the model's specs with a probe on each conjunct of every set filter and property.
# Probe i prints <<"DECIDES", i>> the first time the predicate's value changes with that conjunct TRUE. sites.tsv lists them.
import re,sys,os,shutil,subprocess,collections,glob
import xml.etree.ElementTree as E
jar=os.path.expanduser("~/.cache/rock-solid/tla2tools-1.7.4.jar")
src,out=sys.argv[1:3]; model=os.path.basename(src.rstrip("/"))
skip=set(map(int,sys.argv[3].split(","))) if len(sys.argv)>3 and sys.argv[3] else set()
shutil.rmtree(out,ignore_errors=True); shutil.copytree(src,out)
xml=subprocess.run(["java","-cp",jar,"tla2sany.xml.XMLExporter","-o",model+".tla"],cwd=src,capture_output=True,text=True).stdout
r=E.fromstring(xml); ctx=r.find("context")
bi={e.find("UID").text:e.find("BuiltInKind/uniquename").text for e in ctx if e.find("BuiltInKind") is not None}
defs=[e.find("UserDefinedOpKind") for e in ctx if e.find("UserDefinedOpKind") is not None]
defs=[d for d in defs if d.findtext("location/filename")==model and d.find("body") is not None]
props=set()
for c in glob.glob(src+"/*.cfg"):
    on=False
    for l in open(c):
        if re.match(r"(INVARIANTS?|PROPERT(Y|IES))\b",l): on=True; props|=set(l.split()[1:]); continue
        if re.match(r"[A-Z]",l): on=False
        if on and l.strip() and not l.strip().startswith("\\*"): props.add(l.split()[0])
L=open(f"{src}/{model}.tla").read().split("\n")
off=[0]
for l in L: off.append(off[-1]+len(l)+1)
text="\n".join(L)
def sp(n):
    g=lambda a,b:int(n.findtext(f"location/{a}/{b}"))
    return off[g("line","begin")-1]+g("column","begin")-1, off[g("line","end")-1]+g("column","end")
def op(n):
    u=n.find("operator/BuiltInKindRef/UID"); return bi[u.text] if u is not None else ""
def args(n): return list(n.find("operands")) if n.find("operands") is not None else []
def const(n): return n.findtext("level")=="0" and next(n.iter("FormalParamNodeRef"),None) is None
def conj(n,inlist=False):
    "the conjuncts in boolean position of n, as nodes; n itself when it is none's list"
    o=op(n) if n.tag=="OpApplNode" else ""
    if o in("$ConjList","\\land"):
        for a in args(n): yield from conj(a,True)
        return
    if n.tag=="LetInNode": 
        for b in n.find("body"): yield from conj(b,inlist)
        return
    if inlist: yield n
    if o in("$DisjList","\\lor","=>","\\lnot","$BoundedExists","$BoundedForall","$UnboundedExists","$UnboundedForall","\\equiv"):
        for a in args(n): yield from conj(a)
    if o=="$IfThenElse":
        for a in args(n): yield from conj(a)
preds=[] # (kind, def, node)
seen=set()
def body(n):
    "a property's state or action predicates"
    o=op(n) if n.tag=="OpApplNode" else ""
    if int(n.findtext("level") or 0)<3: yield n; return
    if n.tag=="LetInNode":
        for b in n.find("body"): yield from body(b)
    if o=="$SquareAct": yield args(n)[0]; return
    if o=="$AngleAct": yield args(n)[0]; return
    for a in args(n):
        if a.tag in("OpApplNode","LetInNode"): yield from body(a)
def filters(n):
    if n.tag=="OpApplNode" and op(n)=="$SubsetOf": yield args(n)[0]
    for c in n: yield from filters(c)
for d in defs:
    nm=d.findtext("uniquename"); b=list(d.find("body"))[0]
    if nm in props:
        for p in body(b): preds.append(("property",nm,p))
    for f in filters(d): preds.append(("filter",nm,f))
sites=[]; ins={}
for kind,nm,p in preds:
    a,b=sp(p)
    if (a,b) in ins or p.tag not in("OpApplNode","LetInNode"): continue
    if p.find("location/filename").text!=model: continue
    cs=[]; done=set()
    leaves=list(conj(p))
    if kind=="filter" and not leaves: leaves=[p]
    for c in leaves:
        if sp(c) in done or const(c): continue
        done.add(sp(c)); i=len(sites)+1; sites.append((i,kind,nm,text.count("\n",0,sp(c)[0])+1," ".join(re.sub(r"\\\*.*","",text[sp(c)[0]:sp(c)[1]]).split())))
        if i not in skip: cs.append((i,sp(c)))
    if cs: ins[(a,b)]=cs
def col(p): return p-(text.rfind("\n",0,p)+1)
def blank(a,b): return "TRUE"+re.sub(r"[^\n]"," ",text[a:b])[4:] if b-a>=4 and "\n" not in text[a:a+4] else "TRUE"+re.sub(r"[^\n]"," ",text[a:b])
def render(a,b,own=None):
    "text[a:b] with the probes of every predicate inside it but own"
    o=""; at=a
    for (x,y) in sorted(ins,key=lambda s:(s[0],-s[1])):
        if x<at or y>b or (x,y)==own: continue
        o+=text[at:x]+probe(x,y); at=y
    return o+text[at:b]
def probe(x,y):
    pad="\n"+" "*col(x); s=""
    q=pad+text[x:y]+pad
    for i,(c,d) in ins[(x,y)]:
        m=blank(c,d); m2=text[x:c]+m+text[d:y]
        s+=f"D_({i},{q},{pad}{m2}{pad}) /\\ "
    return f"({s}({pad}{render(x,y,(x,y))}{pad}))"+"\n"+" "*col(y)
new=render(0,len(text))
N=len(sites)
# The probes' operators stand before the first definition: right after EXTENDS.
helper=f"""
D_(i, p_, q_) == IF TLCGet(5000 + i) = 1 THEN TRUE ELSE IF p_ = q_ THEN TRUE ELSE TLCSet(5000 + i, 1) /\\ PrintT(<<"DECIDES", i>>)
ASSUME \\A i_ \\in 1..{N} : TLCSet(5000 + i_, 0)
"""
m=re.search(r"^EXTENDS[^\n]*(\n[ \t]+[A-Z][^\n]*)*",new,re.M)
e=m.group(); e2=e if re.search(r"\bTLC\b",e) else e+", TLC"
new=new[:m.start()]+e2+helper+new[m.end():]
open(f"{out}/{model}.tla","w").write(new)
with open(f"{out}/sites.tsv","w") as f:
    for s in sites: f.write("\t".join(map(str,s))+"\n")
print(model,collections.Counter((k) for _,k,*_ in sites),len(ins),"predicates")
