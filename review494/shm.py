import sqlite3,sys,os,time,signal
sys.path.insert(0,'/root/h'); from matrix import crash,W,t,warm
warm()
p=f'{W}/shm_{os.getpid()}.db'; r,w=os.pipe(); pid=os.fork()
if pid==0:
    c=sqlite3.connect(p,isolation_level=None); c.execute('pragma journal_mode=wal'); c.execute('create table t(i)')
    for i in range(50): c.execute('insert into t values(1)')
    f=os.open(p+'-shm',os.O_RDWR); m=os.sync()
    for i in range(50): c.execute('insert into t values(1)')
    os.sync(); os.write(w,b'x'); time.sleep(100)
os.read(r,1); crash(); os.kill(pid,9); os.waitpid(pid,0)
for s in ('','-wal','-shm'): f=os.open(p+s,os.O_RDONLY); print(s or 'db','read',t(lambda:len(os.pread(f,4096,0)))); os.close(f)
for k in range(3):
    try: c=sqlite3.connect(p,isolation_level=None); print('open',k,c.execute('select count(*) from t').fetchall(), c.execute('insert into t values(2)').rowcount); c.close()
    except Exception as e: print('open',k,repr(e),getattr(e,'sqlite_errorname',''))
