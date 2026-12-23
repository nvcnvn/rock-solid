# progs.py V: programs working when the daemon is killed once; what the user sees after, and whether the printed command ends it
import os,sys,subprocess,time,errno,sqlite3,threading,http.server,urllib.request
V=sys.argv[1]; L='/home/user/lab'; D=f'{L}/{V}/w{os.getpid()}'; os.mkdir(D)
say=lambda n,*a:print(f'{V} {n:12}',*a,flush=True)
def sh(c,t=30):
    r=subprocess.run(c,shell=True,capture_output=True,text=True,timeout=t,cwd=D); return r.returncode,(r.stdout+r.stderr).strip().replace(D+'/','')[-160:].replace('\n',' | ')
h=subprocess.Popen(['bash','-c',f'read x; {L}/$x >/dev/null; echo $?; read'],stdin=subprocess.PIPE,stdout=subprocess.PIPE,text=True)
w=subprocess.Popen(['python3',f'{L}/warm.py',D])
bg={}
def P(n,c): bg[n]=subprocess.Popen(c,shell=True,cwd=D,stdout=open(f'{L}/run/{V}.{n}.out','w'),stderr=subprocess.STDOUT,executable='/bin/bash')
# set-up before the crash
sh('git init -q repo && cd repo && export GIT_AUTHOR_NAME=a && seq 5000 >f && git add f && git commit -qm one'); 
for j in ('delete','wal'):
    c=sqlite3.connect(f'{D}/{j}.db'); c.execute(f'pragma journal_mode={j}'); c.execute('create table t(i)'); c.commit(); c.close()
sh('mkdir src; for i in $(seq 1 60); do echo "int f$i(int x){return x+$i;}" >src/f$i.c; done; printf "all: \$(patsubst %%.c,%%.o,\$(wildcard *.c))\\n%%.o: %%.c\\n\\tgcc -c \$< -o \$@\\n" >src/Makefile; head -c 30000000 /dev/urandom >big')
open(f'{D}/cp.src','wb').write(b'x'*3000000)
time.sleep(2)
logp=f'''
import time,sys
f=open('app.log','a',buffering=1)
for i in range(100000):
    try: f.write('line %d\\n'%i)
    except OSError as e: print('writer',e,flush=True)
    time.sleep(.01)
'''
open(f'{L}/run/logp.py','w').write(logp)
P('log',f'exec python3 {L}/run/logp.py'); time.sleep(.5); P('tail','exec tail -n +1 -F app.log')
sq='''
import sqlite3,sys,time
j=sys.argv[1]; n=0; bad=[]
while True:
    try:
        c=sqlite3.connect(j+'.db',timeout=10); 
        while True: c.execute('insert into t values(?)',(n,)); c.commit(); n+=1; print(n,flush=True); time.sleep(.002)
    except sqlite3.Error as e: print('ERR',e,flush=True); time.sleep(.2)
'''
open(f'{L}/run/sq.py','w').write(sq)
for j in ('delete','wal'): P('sq_'+j,f'exec python3 {L}/run/sq.py {j}')
P('git','cd repo; for i in $(seq 1000); do seq $i 9000 >f; git add f && git commit -qm $i || echo FAIL $i; done')
P('cp','while :; do cp cp.src cp.dst || echo cp-failed; done')
P('tar','while :; do tar cf t.tar src big || echo tar-failed; done')
P('make','cd src; while :; do make -s -j2 || echo make-failed; rm -f *.o; done')
time.sleep(4)
h.stdin.write(f'crash.sh {V}\n'); h.stdin.flush(); assert h.stdout.readline().strip()=='0'
time.sleep(3); w.kill()
for n in ('git','cp','tar','make','sq_delete','sq_wal'): subprocess.run(['pkill','-P',str(bg[n].pid)]); bg[n].kill()
time.sleep(.5)
out=lambda n:open(f'{L}/run/{V}.{n}.out').read().splitlines()
def errs(n): return [l for l in out(n) if 'rror' in l or 'fail' in l.lower() or 'fatal' in l or 'ERR' in l or 'Bus' in l][:4]
r=sh('tail -n1 app.log; cat app.log | wc -l'); say('log','new reader:',r,'follower:',errs('tail') or 'no error','its last line:',out('tail')[-1:],'writer:',out('log')[-1:])
time.sleep(1); say('log','a second later, new reader:',sh('tail -n1 app.log'))
ino=os.stat(f'{D}/app.log').st_ino
r=subprocess.run(f"find {L}/{V} -xdev -inum {ino} -exec sync {{}} ';'",shell=True,capture_output=True,text=True); say('log','printed command:',r.returncode,r.stderr.strip()[-60:],'-> reader',sh('tail -n1 app.log'))
g=[l for l in open(f'{D}/app.log',errors='replace')]; say('log','lines',len(g),'damaged',sum(1 for l in g if not l.startswith('line ')))
say('git','during:',errs('git') or 'no error','| fsck:',sh('cd repo; git fsck --full 2>&1 | tail -3'),'status:',sh('cd repo; rm -f .git/index.lock; git status --short | head -3'),'commit:',sh('cd repo; seq 7 >f; git add f && git commit -qm after && echo committed'))
for j in ('delete','wal'):
    n=[int(l) for l in out('sq_'+j) if l.isdigit()]
    try: c=sqlite3.connect(f'{D}/{j}.db'); q=(c.execute('pragma integrity_check').fetchone()[0],c.execute('select count(*) from t').fetchone()[0])
    except sqlite3.Error as e: q=repr(e)
    say('sqlite '+j,'during:',errs('sq_'+j) or 'no error','| committed',n[-1:],'after:',q)
say('cp','during:',errs('cp') or 'no error','| copy again:',sh('cp cp.src cp.dst && cmp cp.src cp.dst && echo same'))
say('tar','during:',errs('tar') or 'no error','| again:',sh('tar cf t.tar src big && tar tf t.tar | wc -l'))
say('make','during:',errs('make') or 'no error','| again:',sh('cd src; make -s && ls *.o | wc -l'))
say('mount','log:',[l[20:] for l in open(max((f'{L}/run/{f}' for f in os.listdir(f'{L}/run') if f.startswith(V+'.') and f.endswith('.log')),key=os.path.getmtime)).read().splitlines() if 'lost' in l][:3])
for b in bg.values(): b.kill()
