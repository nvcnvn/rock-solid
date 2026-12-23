# mut.py WORKER N: undoes product lines one at a time in a copy of the tree and names the tests that fail
import subprocess,sys,os,re,time
W,N=int(sys.argv[1]),int(sys.argv[2]); T=f'/home/user/mut{W}'
if not os.path.isdir(T): subprocess.check_call(['git','-C','/home/user/rock-solid','worktree','add','-q','--detach',T,'5844ea67c'])
S='internal/fsclient/'; F='internal/frontend/fuse/'; K='./internal/fsclient'; U='./internal/frontend/fuse'
M=[ # name, file, old, new, package
('A adopt: a Lost handle is no loss of the file',S+'adopt.go','		if a.Lost {\n			m.lose(a.Ino, EIO)\n		}\n','',K),
('A lost: a FLUSH takes owes too',S+'adopt.go','(h.owes == 0 || r.Opcode == fuseproto.OpFlush)','(h.owes == 0)',K),
('A lost: FSYNC keeps h.owes',S+'adopt.go','		h.owes = 0\n		m.reported(h.ino)','		m.reported(h.ino)',K),
('A lost: FSYNC does not end the file loss',S+'adopt.go','		h.owes = 0\n		m.reported(h.ino)','		h.owes = 0',K),
('A lost: a FLUSH leaves nothing for the FSYNC',S+'adopt.go','		h.owes = h.lost\n','		h.owes = 0\n',K),
('A lost: errno of owes dropped (EIO always)',S+'adopt.go','cmp.Or(h.lost, h.owes, EIO)','cmp.Or(h.lost, EIO)',K),
('A open: O_DSYNC direct again',S+'attrs.go',' && o.req.Flags&openDsync == 0','',K),
('A open: owes nothing',S+'attrs.go','		m.owe(h, ino)\n','',K),
('A dump: no unreported mark',S+'dump.go','		{!fenced && h.lost == 0 && h.owes != 0, "unreported"},\n','','./internal/fsclient ./internal/ops'),
('A fenced fsync does not report',S+'fsclient.go','		m.refusedSync(r)\n','',K),
('A lose: state not marked changed',S+'losses.go','func (m *Machine) lose(ino uint64, e fuseproto.Errno) {\n	m.changed = true\n','func (m *Machine) lose(ino uint64, e fuseproto.Errno) {\n',K),
('A lose: a later errno not taken',S+'losses.go','		m.unreported[i].errno = e\n		return','		return',K),
('A lose: no bound',S+'losses.go','len(m.unreported) == MaxUnreported','false',K),
('A reported: state not marked changed',S+'losses.go','slices.Delete(m.unreported, i, i+1), true','slices.Delete(m.unreported, i, i+1), m.changed',K),
('A dropped: a new session loses nothing',S+'losses.go','		n.lossy = true\n		m.lose(ino, EIO)','		n.lossy = true',K),
('A tellLoss: the file keeps no loss',S+'writeback.go','	m.lose(m.dataIno(o), e)\n','',K),
('A Unreported: owes not handed over',S+'losses.go','		if h.owes != 0 {\n			dst = append','		if false {\n			dst = append',K),
('A Unreported: fenced or unheld handles listed',S+'losses.go','		if h.session != m.cfg.Session || h.unheld {\n			continue\n		}\n','',K),
('A adoptUnreported: owes on any inode',S+'losses.go','h != nil && h.ino == l.Ino','h != nil',K),
('A mount: losses dropped at take',S+'mount.go','		g.m.adoptUnreported(g.unreported)\n','',K+' '+U),
('A mount: no machine, no losses in the state',S+'losses.go','		return append(dst, g.unreported...)\n','		return dst\n',K+' '+U),
('A daemon: state losses not resumed',F+'daemon.go','	d.g.ResumeUnreported(st.Unreported)\n','',U+' ./cmd/rock-solid'),
('A state: losses not in current()',F+'state.go','d.g.FirstSent(d.st.FirstSent[:0]), d.g.Unreported(d.st.Unreported[:0])','d.g.FirstSent(d.st.FirstSent[:0]), d.st.Unreported[:0]',U+' ./cmd/rock-solid'),
('A state: tail not written first',F+'state.go','len(st.Unreported) > 0)\n	}','false)\n	}',U),
('A state: no cap on the count read',F+'statelosses.go','k == 0 || k > maxStateLosses','k == 0',U),
('A2 Unreported: Told not handed over',S+'losses.go','			dst = append(dst, told)\n','			_ = told\n',K),
('A2 Told although unsaved',S+'losses.go',' && !unsaved(m.nodes[h.ino])','',K),
('A2 Told although unreported',S+'losses.go',' && m.unreportedOf(h.ino) < 0','',K),
('B read: served beside a loss',S+'io.go','m.unreadable(ino) || ','',K),
('B unreadable: not logged',S+'losses.go','		m.losses = append(m.losses, Loss{Ino: ino, Errno: l.errno, Unread: true})\n','',K),
('B unreadable: logged each time',S+'losses.go','	if l.refused == 0 {','	if true {',K),
('B facts: named for ever',S+'losses.go',' && now < l.refused+unreadFor','',K),
('B facts: no limit on lines',S+'losses.go',' && len(dst) < ops.MaxMountLines','',K+' ./internal/ops'),
('B unlink of the last name keeps the loss',S+'ns.go','				m.reported(o.child)\n','',K),
('B unlink of any name ends the loss',S+'ns.go','if n.attr.Nlink--; n.attr.Nlink == 0 {','if n.attr.Nlink--; true {',K),
('B rename over the last name keeps the loss',S+'rename.go','				m.reported(o.over)\n','',K),
('B rename over any name ends the loss',S+'rename.go','if n.attr.Nlink--; n.attr.Nlink == 0 {','if n.attr.Nlink--; true {',K),
('B cut to 0 keeps the loss',S+'ns.go','		if s.Valid&fuseproto.AttrSize != 0 && o.attr.Size == 0 {\n			m.reported(ino)\n		}\n','',K),
('B any setattr of an empty file ends it',S+'ns.go','s.Valid&fuseproto.AttrSize != 0 && o.attr.Size == 0 {\n			m.reported','o.attr.Size == 0 {\n			m.reported',K),
('B unheard: an Unread entry hides a loss',S+'losses.go','l.Ino == ino && !l.Unread','l.Ino == ino',K),
('B status: no mount_unread rule','internal/ops/mounts.go','	if n := len(m.UnreadFiles); n > 0 {','	if n := len(m.UnreadFiles); n > 99 {','./internal/ops ./cmd/rock-solid'),
('B explain: no unread line','internal/ops/mounts.go','	for _, ino := range m.UnreadFiles {','	for _, ino := range m.UnreadFiles[:0] {','./internal/ops ./cmd/rock-solid'),
('B log: no unread line','cmd/rock-solid/mount_linux.go','		if l.Unread {','		if false {','./cmd/rock-solid'),
]
for i,(name,f,old,new,pk) in enumerate(M):
    if i%N!=W or i<int(sys.argv[3]): continue
    p=f'{T}/{f}'; s=open(p).read()
    if s.count(old)!=1: print(f'{i:2} {name}: PATTERN x{s.count(old)}',flush=True); continue
    open(p,'w').write(s.replace(old,new)); t=time.time()
    res=[]
    # the scripted tests first, then the seeded runs of the same package only if nothing scripted failed
    T1='Loss|Fsync|OSync|Unread|Read.*Loss|BytesFromBefore|Told|Unheard|State|Losses|Mark|Fence|Leaves|Adopt|Restart|Rules|Facts|Logs'
    SEED='Run$|Runs$|TheMounts|Seed|Plant|Fuzz|Random|Scan'
    for stage in (['-run',T1,'-skip',SEED],['-skip',SEED],['-run','LateHandles|LateRead|TestLost|MountsRun|TestTheMounts|TestMounts','-failfast']):
        r=subprocess.run(['go','test','-count=1','-timeout','8m']+stage+pk.split(),cwd=T,capture_output=True,text=True); o=r.stdout+r.stderr
        res=re.findall(r'^--- FAIL: (\S+)',o,re.M)
        if not res and r.returncode: res=['(build or timeout) '+o[-300:].replace('\n',' ')]
        if res: break
    open(p,'w').write(s)
    print(f'{i:2} {name}: '+(', '.join(sorted(set(res))[:4]) or 'NO TEST FAILS')+f'  [{int(time.time()-t)}s]',flush=True)
