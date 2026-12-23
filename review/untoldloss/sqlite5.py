# sqlite4.py V: ten WAL databases (synchronous=NORMAL), each with a checkpointed table of 1 row and 20 commits not yet synced; daemon and application die; then sqlite opens each again, twice
import os,sys,subprocess,time,sqlite3,signal,collections
V=sys.argv[1]; L='/home/user/lab'; D=f'{L}/{V}/sd{os.getpid()}'; os.mkdir(D); N=10
warm=subprocess.Popen(['python3',f'{L}/warm.py',D]); time.sleep(4)
app=subprocess.Popen(['python3','-c','''
import sqlite3,sys,time
cs=[]
for k in range(10):
    c=sqlite3.connect(f'{sys.argv[1]}/{k}.db',isolation_level=None); c.execute('pragma journal_mode=wal'); c.execute('pragma synchronous=normal'); c.execute('create table t(i)'); c.execute('insert into t values(0)'); c.execute('pragma synchronous=full'); [c.execute('insert into t values(2)') for _ in range(9)]; c.execute('pragma synchronous=normal'); cs.append(c)
for c in cs:
    for i in range(20): c.execute('insert into t values(1)')
print('ready',flush=True); time.sleep(99)''',D],stdout=subprocess.PIPE,text=True)
app.stdout.readline(); os.kill(int(open(f'{L}/run/{V}.pid').read()),signal.SIGKILL); app.kill(); warm.kill(); time.sleep(.2); subprocess.run([f'{L}/start.sh',V]); app.wait()
def look(k):
    try: c=sqlite3.connect(f'{D}/{k}.db',timeout=2); r=c.execute('pragma integrity_check').fetchone()[0]+f", {c.execute('select count(*) from t').fetchone()[0]} rows"; c.close(); return r
    except sqlite3.Error as e: return str(e)
for t in ('first open','second open','third open'): print(V,t,dict(collections.Counter(look(k) for k in range(N))),flush=True)
subprocess.run(f'sync {D}/*-wal {D}/*.db',shell=True,capture_output=True); print(V,'after sync of each file by hand',dict(collections.Counter(look(k) for k in range(N))),flush=True)
