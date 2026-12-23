import sys, re, shutil, subprocess, os
S=os.environ["OUT"]  # a scratch folder; run as OUT=/tmp/x undo.py NAME
ROOT=os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
M={
 "1-own-dup": ("lanecloud.py","if c in cloud and cloud[c] not in own.values()]","if c in cloud]"),
 "2-trim-report": ("lanecloud.py","    while lane.files_of([sha]) == {REPORT}:\n        sha = must(\"rev-parse\", f\"{sha}^\")\n",""),
 "3-stands-yield": ("lane.py","    if on and any(c[0] == \"+\" for c in must(\"cherry\", base, on[\"at\"]).splitlines()):","    if False:"),
 "4-ready-odd": ("lanecloud.py","if ready and ready[\"commit\"] == tip and not odd:","if ready and ready[\"commit\"] == tip:"),
 "5-refused-list": ("machines.py",'"fetch", "publish", "restack", ',""),
 "6-push-check": ("cloud-push.sh",'scripts/private-check.sh "$(git merge-base origin/main "$tip")" "$tip" ||','true ||'),
 "7-three-jobs": ("ci-supply.py","if own_hosted + taken + HOSTED > CLOUD_JOBS:","if False:"),
 "8-box-names": ("boxrun.sh","! flock -n 8 || { suffix=$n; break; }","{ suffix=1; break; }"),
 "9-same-was": ("lanecloud.py","odd = lane.same(tip, now, target, at)","odd = lane.same(tip, now, target)"),
 "a-left-since": ("lane.py","return on if on and ancestor(on[\"at\"], f\"refs/heads/{l['branch']}\") else None","return on"),
}
n=sys.argv[1]; f,a,b=M[n]; d=f"{S}/mut/{n}"; shutil.rmtree(d,ignore_errors=True); shutil.copytree(f"{ROOT}/scripts",d+"/scripts",symlinks=True)
p=f"{d}/scripts/dev/{f}"; s=open(p).read(); assert s.count(a)==1,(n,s.count(a)); open(p,"w").write(s.replace(a,b))
env=dict(os.environ,RS_DEV_CLOUD=""); res=[]
for t in ("lanecloud","cloud"):
    r=subprocess.run(["bash",f"{d}/scripts/dev/{t}-selftest.sh"],env=env,capture_output=True,text=True,stdin=subprocess.DEVNULL)
    res.append(f"{t}: "+("PASS" if r.returncode==0 else "; ".join(l[5:110] for l in r.stdout.splitlines() if l.startswith("FAIL"))[:260]))
print(n, "|", " | ".join(res), flush=True); shutil.rmtree(d)
