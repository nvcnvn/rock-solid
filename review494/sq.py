# SQLite across a daemon crash: WAL mode with synchronous=NORMAL, and a rollback journal
import sqlite3,sys,os,time,subprocess
sys.path.insert(0,'/root/h'); from matrix import crash,W,warm
def ex(c,q,*a):
    try: return c.execute(q,*a).fetchall()
    except Exception as e: return f'{type(e).__name__}: {e} [{getattr(e,"sqlite_errorname","")}]'
warm()
for mode in ('wal','delete'):
    warm(); p=f'{W}/sq_{mode}_{os.getpid()}.db'; c=sqlite3.connect(p,isolation_level=None); 
    print('==',mode,ex(c,f'pragma journal_mode={mode}'),ex(c,'pragma synchronous=normal'))
    ex(c,'pragma wal_autocheckpoint=0'); ex(c,'create table t(i integer primary key,v text)')
    ex(c,'begin'); [ex(c,'insert into t values(?,?)',(i,'a'*500)) for i in range(400)]; ex(c,'commit'); print('ckpt',ex(c,'pragma wal_checkpoint(restart)'))
    ex(c,"update t set v=replace(v,'a','b')"); print('ckpt2',ex(c,'pragma wal_checkpoint(restart)'))
    for k in range(5): r=ex(c,"update t set v=replace(v,'b','c') where i between ? and ?",(k*80,k*80+79))
    print('commit',r); crash()
    print('same conn read',str(ex(c,'select v like "c%",count(*) from t group by 1'))[:90]); print('commit after',ex(c,"update t set v='d' where i=1"))
    for i in range(3): print('checkpoint',i,ex(c,'pragma wal_checkpoint(truncate)'))
    print('same conn read',str(ex(c,'select v like "c%",count(*) from t group by 1'))[:90]); print('integrity same conn',str(ex(c,'pragma integrity_check'))[:200])
    print('commit',ex(c,"update t set v='e' where i=2"));
    r=subprocess.run([sys.executable,'-c',f'''
import sqlite3
c=sqlite3.connect({p!r},isolation_level=None)
def ex(q):
    try: return str(c.execute(q).fetchall())[:200]
    except Exception as e: return repr(e)+getattr(e,"sqlite_errorname","")
print(ex("select substr(v,1,1),count(*) from t group by 1"),ex("pragma integrity_check"),ex("update t set v='f' where i=3"))'''],capture_output=True,text=True); print('new process:',r.stdout,r.stderr[-200:])
    print('files',[(f,os.path.getsize(W+'/'+f)) for f in os.listdir(W) if f.startswith(os.path.basename(p))]); c.close()
