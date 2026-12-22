#!/usr/bin/env python3
# zzmut.py i k: runs mutants i of k; prints KILLED or LIVED per mutant.
import subprocess, sys, re, time
C='internal/chunkstore/'
M=[
('second-pass-takes-reserve',C+'cleaner.go','if len(s.cl.passes) > 0 && p == s.cl.passes[0] {','if len(s.cl.passes) > 0 {','cs'),
('reserve-3-records',C+'cleaner.go','return 5 * int(','return 3 * int(','cs'),
('reserve-2-records',C+'cleaner.go','return 5 * int(','return 2 * int(','cs'),
('reserve-1-record',C+'cleaner.go','return 5 * int(','return 1 * int(','cs'),
('batch-unbounded',C+'cleaner.go','cleanBatch = 2 * core.BlocksPerChunk','cleanBatch = 1 << 20','cs'),
('only-first-batch',C+'cleaner.go','if !j.failed && !j.bad && j.issued < len(j.listed) {','if false {','cs'),
('batched-not-reset',C+'cleaner.go','j.copied, j.batched, j.phase = j.issued, 0, jobData','j.copied, j.phase = j.issued, jobData','cs'),
('copied-not-moved',C+'cleaner.go','j.copied, j.batched, j.phase = j.issued, 0, jobData','j.batched, j.phase = 0, jobData','cs'),
('finish-leaks',C+'cleaner.go','	freePieces(ctx, j.listed)\n	s.cl.retry','	s.cl.retry','cs'),
('install-leaks',C+'cleaner.go','		freePieces(ctx, j.pieces)\n		return\n	}\n	s.endJob','		return\n	}\n	s.endJob','cs'),
('reset-leaks',C+'cleaner.go','			freePieces(ctx, p.job.listed)\n','			_ = p\n','cs'),
('copy-error-leaks',C+'cleaner.go','		j.failed = true\n		freePieces(ctx, j.pieces)\n','		j.failed = true\n','cs'),
('batch-cost-uncharged',C+'cleaner.go','return s.log.CopyCost(live) + (max(live, 1)-1)/cleanBatch*s.log.CopyCost(1)','return s.log.CopyCost(live)','cs'),
('failed-batch-goes-on',C+'cleaner.go','if !j.failed && !j.bad && j.issued < len(j.listed) {','if !j.bad && j.issued < len(j.listed) {','cs'),
('bad-batch-goes-on',C+'cleaner.go','if !j.failed && !j.bad && j.issued < len(j.listed) {','if !j.failed && j.issued < len(j.listed) {','cs'),
('victim-freed-after-first-batch-failed',C+'cleaner.go','if !j.failed && !j.bad && s.free(ctx, j.segment) == nil {','if s.free(ctx, j.segment) == nil {','cs'),
('remote-pieces-always-reserve','internal/raftshard/host_checkpoint.go','if !slices.ContainsFunc(h.pieces, func(p remotePiece) bool { return !p.failed }) {','if true || slices.ContainsFunc(h.pieces, func(p remotePiece) bool { return !p.failed }) {','raft'),
('pool-cleaning-first','internal/core/pool.go','	if !ok {\n		start, ok = p.findRun(want, p.low, edge)\n	}\n	if !ok && cleaning {','	if cleaning {\n		start, ok = p.findRun(want, max(len(p.blocks)-p.cleaning, p.low), len(p.blocks))\n	}\n	if !ok {\n		start, ok = p.findRun(want, p.low, edge)\n	}\n	if !ok && cleaning {','core'),
('pool-recovery-into-cleaning','internal/core/pool.go','max(edge, p.low), len(p.blocks)-p.cleaning)','max(edge, p.low), len(p.blocks))','core'),
('pool-cleaning-used-uncounted','internal/core/pool.go','		p.cleaningUsed += run * bytes\n','','core'),
('pool-cleaning-edge','internal/core/pool.go','start, ok = p.findRun(want, max(len(p.blocks)-p.cleaning, p.low), len(p.blocks))','start, ok = p.findRun(want, max(edge, p.low), len(p.blocks))','core'),
('relog-next-always',C+'relog.go','	if due {\n		rl.next = written + s.cfg.Log.MaxReplayBytes/4\n	}','	rl.next = written + s.cfg.Log.MaxReplayBytes/4','cs'),
('relog-only-after-window-held',C+'relog.go','min(lag, max(held, uint64(s.sb.SegmentBlocks)*core.BlockSize))','min(lag, 2*max(held, uint64(s.sb.SegmentBlocks)*core.BlockSize))','cs'),
('relog-no-lag',C+'relog.go','min(lag, max(held, uint64(s.sb.SegmentBlocks)*core.BlockSize))','0','cs'),
('hold-from-since',C+'recover.go','case now-min(c.last, now) >= c.hold:','case now-min(c.since, now) >= c.hold:','cs'),
('hold-end-drops-blocks',C+'recover.go','*c = copyShort{blocks: c.blocks, hold: c.hold}','*c = copyShort{hold: c.hold}','cs'),
('hold-max-gone',C+'recover.go','min(max(2*c.hold, copyFullHold), copyFullMax)','max(2*c.hold, copyFullHold)','cs'),
('hold-always-first',C+'recover.go','min(max(2*c.hold, copyFullHold), copyFullMax)','copyFullHold','cs'),
('empty-without-leftoff',C+'replica_recover.go','c.Empty && leftOff(c, l.todo[j].kept)','c.Empty','cs'),
('empty-kept0-member',C+'replica_recover.go','targets: 1 << s, empty: cv.Version == 0}','targets: 1 << s}','cs'),
('empty-kept0-primary',C+'replica_recover.go','targets: 1 << s, empty: k.kept == 0}','targets: 1 << s}','cs'),
('empty-whole0',C+'index.go','Empty: ch.Whole != 0 && emptyAfter','Empty: emptyAfter','cs'),
('empty-counts-holes',C+'store_peer.go','ok && e.LBA != 0 {','ok {','cs'),
('empty-ignores-epoch',C+'store_peer.go',' && binary.BigEndian.Uint64(it.Key()[chunkKeySize:]) == 0; ok','; ok','cs'),
('empty-write-not-counted',C+'replica_recover.go','if !t.empty && !t.write && !r.plant.copyPastGrants {','if !t.write && !r.plant.copyPastGrants {','cs'),
('urgent-ignores-roomless',C+'replica_recover.go','return (!l.roomless || t.empty) && c != 0','return c != 0','cs'),
]
RUN={'cs':['-skip','ZZ|TestMetamorphic','./internal/chunkstore'],'raft':['./internal/raftshard'],'core':['-skip','ZZ','./internal/core']}
i,k=int(sys.argv[1]),int(sys.argv[2])
only=sys.argv[3:]
for n,(name,f,a,b,where) in enumerate(M):
    if n%k!=i or only and name not in only: continue
    s=open(f).read()
    if s.count(a)!=1:
        print('NOAPPLY',name,s.count(a),flush=True); continue
    open(f,'w').write(s.replace(a,b))
    t=time.time()
    try:
        p=subprocess.run(['go','test','-count=1','-timeout','20m']+RUN[where],stdout=subprocess.PIPE,stderr=subprocess.STDOUT,text=True)
    finally:
        open(f,'w').write(s)
    fails=re.findall(r'^\s*--- FAIL: (\S+)',p.stdout,re.M)
    st='LIVED' if p.returncode==0 else 'KILLED' if fails or 'panic:' in p.stdout else 'BUILD?'
    print(st,name,'%ds'%(time.time()-t),' '.join(fails[:4]),flush=True)
    if st=='BUILD?': print(p.stdout[-600:],flush=True)
