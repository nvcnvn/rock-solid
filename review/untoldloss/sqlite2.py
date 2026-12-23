# sqlite2.py V: daemon and application die together; the application starts again
import os,sys,subprocess,time,sqlite3,signal
V=sys.argv[1]; L='/home/user/lab'; D=f'{L}/{V}/sq{os.getpid()}'; os.mkdir(D)
w=subprocess.Popen(['python3',f'{L}/warm.py',D])
prog='''
import sqlite3,sys
j,s,p=sys.argv[1:4]; c=sqlite3.connect(p,isolation_level=None,timeout=10); c.execute('pragma journal_mode='+j); c.execute('pragma synchronous='+s); c.execute('create table if not exists t(i integer primary key,b)')
i=0
while True: i+=1; c.execute('insert into t values(?,?)',(i,'x'*3000)); print(i,flush=True)
'''
R={}
for j,s in [('wal','normal'),('wal','full'),('delete','full'),('delete','normal'),('delete','off'),('truncate','full')]:
    n=f'{j}-{s}'; R[n]=subprocess.Popen(['python3','-c',prog,j,s,f'{D}/{n}.db'],stdout=open(f'{L}/run/{V}.{n}','w'),stderr=subprocess.STDOUT)
time.sleep(6)
os.kill(int(open(f'{L}/run/{V}.pid').read()),signal.SIGKILL)
for p in list(R.values())+[w]: p.send_signal(signal.SIGKILL)
time.sleep(.3); subprocess.run([f'{L}/start.sh',V],stdin=subprocess.DEVNULL)
for p in R.values(): p.wait()
def look(n):
    try:
        c=sqlite3.connect(f'{D}/{n}.db',timeout=3); r=(c.execute('select count(*) from t').fetchone()[0],c.execute('pragma integrity_check').fetchone()[0]); c.execute('insert into t(b) values(1)'); c.commit(); c.close(); return r
    except sqlite3.Error as e: return f'{type(e).__name__}: {e}'
for n in R:
    acked=[l for l in open(f'{L}/run/{V}.{n}').read().split() if l.isdigit()][-1:]
    a=look(n); time.sleep(.2); b=look(n); fs=sorted(f for f in os.listdir(D) if f.startswith(n))
    s=[(f[len(n):],subprocess.run(['sync',f'{D}/{f}'],capture_output=True).returncode) for f in fs] if isinstance(b,str) else ''
    print(f'{V} {n:15} acked {acked} | restarted: {a} | again: {b} | sync each file {s} -> {look(n) if s else ""}',flush=True)
