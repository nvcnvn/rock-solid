#!/usr/bin/env python3
# mut.py PART PARTS: plants each mutant in a copy of internal/, runs the tests that could see it, prints killed or LIVES.
import os,re,shutil,subprocess,sys,tempfile
part,parts=int(sys.argv[1]),int(sys.argv[2])
D='internal/disklog/';C='internal/chunkstore/'
M=[
('takes-any-durable',D+'recovery_taken.go','(h.Record.LSN == h.Record.Durable+1 || r.cfg.Plants.DecisionUnlisted) &&','true &&'),
('takes-no-marker',D+'recovery_taken.go','return e.Kind == EntryDecision })','return isDecisionKind(&e) })'),
('taken-keeps-dropped',D+'recovery_taken.go','isDecisionKind(&e) && e.Kind != EntryDropped','isDecisionKind(&e)'),
('taken-lost-too',D+'recovery_taken.go','!r.isLost(t.lsn) && (t.mark','(t.mark'),
('taken-below-durable',D+'recovery_taken.go','(t.mark || t.lsn > r.durable)','true'),
('taken-marks-never',D+'recovery_taken.go','(t.mark || t.lsn > r.durable)','(!t.mark && t.lsn > r.durable)'),
('taken-one-late',D+'recovery_taken.go','if t.Durable >= lsn {','if t.Durable+1 >= lsn {'),
('taken-one-early',D+'recovery_taken.go','if t.Durable >= lsn {','if t.Durable > lsn {'),
('taken-unsorted',D+'recovery_taken.go','	slices.SortStableFunc(ts','	_ = cmp.Compare[int]\n	if false {\n	}\n	func(...any) {}(ts); _ = func() { slices.SortStableFunc(ts'),
('round-beside',D+'groupcommit.go','if !ok || l.count > 0 && l.decisionNext() {','if !ok {'),
('marker-joins-round',D+'groupcommit.go','err != nil || l.count > 0 && e.Kind == EntryDecision && !l.cfg.Plants.DecisionUnlisted {','err != nil {'),
('doubt-erases',D+'recovery_held.go','		if !r.takes(&d.RecordHeader) {\n			return nil\n		}\n	}\n	r.noteTaken','		return nil\n	}\n	r.noteTaken'),
('blobdoubt-erases',D+'recovery_held.go','		if !r.takes(&d.RecordHeader) {\n			return nil\n		}\n	}\n	if mark','		return nil\n	}\n	if mark'),
('dropped-not-noted',D+'recovery_held.go','	r.noteTaken(&d.RecordHeader, false)\n',''),
('mark-not-noted',D+'recovery_held.go','	r.noteTaken(h, true)\n',''),
('take-all-replay',C+'doubt.go','		if t.Durable < s.replayLSN {\n			continue\n		}\n',''),
('take-not-at-point',C+'doubt.go','t.Durable < s.replayLSN','t.Durable <= s.replayLSN'),
('take-at-own-lsn',C+'doubt.go','LSN: t.Durable, Entries','LSN: t.Durable + 1, Entries'),
('take-only-at-end',C+'store.go','cmp.Or(s.takeDecisions(ev.LSN), s.replay(ev))','cmp.Or(nil, s.replay(ev))'),
('take-never-at-end',C+'store_peer.go','	if err := s.takeDecisions(math.MaxUint64); err != nil {\n		return nil, err\n	}\n',''),
('lost-past-strict',C+'store_peer.go','ev.LSN >= lost //','ev.LSN > lost //'),
('doubt-before-taken',C+'store_peer.go','	if err := s.takeDecisions(math.MaxUint64); err != nil {\n		return nil, err\n	}\n	s.doubt = s.keepDoubt(s.rec.Doubted())\n','	s.doubt = s.keepDoubt(s.rec.Doubted())\n	if err := s.takeDecisions(math.MaxUint64); err != nil {\n		return nil, err\n	}\n'),
('misses-anyone',C+'keep.go','r.decided < e.Activated && upIn(e, r.disk, e.Activated)','r.decided < e.Activated'),
('misses-never',C+'keep.go','r.decided < e.Activated && upIn(e, r.disk, e.Activated)','false && upIn(e, r.disk, e.Activated)'),
('misses-member-down',C+'keep.go','upIn(e, r.disk, e.Activated)','slices.ContainsFunc(membersIn(e, e.Activated), func(m Member) bool { return m.Disk == r.disk })'),
('misses-by-two',C+'keep.go','r.decided < e.Activated &&','r.decided+1 < e.Activated &&'),
('misses-past-only',C+'keep.go','r.decided < e.Activated && upIn','r.decided < e.Activated && e.Activated < e.Interval && upIn'),
]
RUN={'d':'Decision|Doubt|Mark|Torn|Rebuilt|Lost|Rot|Header|Commit|Round|Cut','c':'Decision|Doubt|Served|Torn|Unfound|GiveUp|Lost|Rolled|Drop|Peering|Left|Planted|Former|Full|PowerCut'}
root=os.getcwd()
def test(pkg,run,cwd):
    return subprocess.run(['go','test','-count=1','-timeout','25m','-parallel','4','-failfast','-run',run,'./'+pkg],cwd=cwd,capture_output=True,text=True)
for i,(n,f,a,b) in enumerate(M):
    if i%parts!=part: continue
    t=tempfile.mkdtemp(prefix='mut-')
    subprocess.run('git archive HEAD | tar x -C '+t,shell=True,cwd=root,check=True)
    p=os.path.join(t,f);s=open(p).read()
    if s.count(a)!=1: print('BADMUT',n,s.count(a),flush=True);continue
    s=s.replace(a,b)
    if n=='taken-unsorted':
        s=re.sub(r"_ = func\(\) \{ slices.SortStableFunc\(ts.*\n", "",s).replace("	_ = cmp.Compare[int]\n	if false {\n	}\n	func(...any) {}(ts); ","	_ = cmp.Compare[int]\n")
    open(p,'w').write(s)
    res=[]
    for pkg,k in ((D[:-1],'d'),(C[:-1],'c')):
        if f.startswith(C) and k=='d': continue
        r=test(pkg,RUN[k],t)
        o=r.stdout+r.stderr
        if r.returncode:
            res=['build failed: '+o[:400]] if 'build failed' in o else sorted(set(re.findall(r'^\s*--- FAIL: (\S+)',o,re.M)))[:4] or [o[-300:]]
            break
    print('killed' if res else 'LIVES',n,res,flush=True)
    shutil.rmtree(t,ignore_errors=True)
