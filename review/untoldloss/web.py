# web.py V: a cp interrupted by the daemon's crash and served over HTTP; a log rotated after the crash; a graceful hand-over; a closed file's loss across a rollback
import os,sys,subprocess,time,errno,signal
V=sys.argv[1]; L='/home/user/lab'; D=f'{L}/{V}/web{os.getpid()}'; os.mkdir(D); port=18000+{'O':1,'A':2,'B':3}[V]
h=subprocess.Popen(['bash','-c',f'while read x; do {L}/$x >/dev/null 2>&1; echo $?; done'],stdin=subprocess.PIPE,stdout=subprocess.PIPE,text=True)
def run(c): h.stdin.write(c+'\n'); h.stdin.flush(); return h.stdout.readline().strip()
srv=subprocess.Popen(['python3','-m','http.server',str(port),'-d',D],stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL)
warm=subprocess.Popen(['python3',f'{L}/warm.py',D])
def sh(c): r=subprocess.run(c,shell=True,capture_output=True,text=True,cwd=D); return r.returncode,(r.stdout+r.stderr).strip()[-110:].replace('\n',' | ')
def E(f,*a):
    try: r=f(*a)
    except OSError as e: return errno.errorcode[e.errno]
    return 'ok' if r is None else r
sh('yes new | head -c 9000000 >/tmp/page.%s; yes old | head -c 9000000 >page'%V); time.sleep(3)
# a cp slowed so that the crash falls inside it: same calls as cp's, one descriptor, 128 KiB writes
slow=subprocess.Popen(['python3','-c','''
import os,sys,time
s=open(sys.argv[1],'rb'); d=os.open(sys.argv[2],os.O_WRONLY)
while b:=s.read(131072): os.write(d,b); time.sleep(.06)
try: os.close(d); print('copy: ok')
except OSError as e: print('copy:',e.strerror)''','/tmp/page.'+V,D+'/page'],stdout=subprocess.PIPE,text=True)
lg=subprocess.Popen(['bash','-c','exec 3>>app.log; for i in $(seq 100000); do echo "line $i" >&3 || echo lost; sleep .01; done'],cwd=D,stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL)
time.sleep(1.5); run(f'crash.sh {V}'); g=lambda:sh(f"curl -s -m 5 -o /tmp/got.{V} -w '%{{http_code}} %{{size_download}} bytes' http://127.0.0.1:{port}/page; echo; sort /tmp/got.{V} | uniq -c | tr '\\n' ' '; : >/tmp/got.{V}")
print(V,'served during the copy:',g(),flush=True)
print(V,slow.communicate()[0].strip(),'| served after it:',g(),'| cp again:',sh(f'cp /tmp/page.{V} page'),g(),flush=True)
print(V,'log rotated: ',sh('mv app.log app.log.1 && gzip -k app.log.1; ls app.log*'),'| grep:',sh('grep -c line app.log.1'),flush=True)
lg.kill(); lg.wait(); print(V,'the writer ended; gzip again:',sh('gzip -kf app.log.1'),flush=True)
# graceful: SIGTERM, then a successor; a buffered write must survive and an old loss must stay
F={}
for n in ('grace','closed'):
    a=os.open(f'{D}/{n}',os.O_RDWR|os.O_CREAT); os.pwrite(a,b'o'*8192,0); os.fsync(a); os.pwrite(a,b'n'*4096,0); F[n]=a
open(f'{L}/run/term.sh','w').write(f'#!/bin/bash\np=$(cat {L}/run/$1.pid); kill $p; for i in $(seq 100); do kill -0 $p 2>/dev/null || break; sleep .1; done; exec {L}/start.sh $1 $2\n'); os.chmod(f'{L}/run/term.sh',0o755)
print(V,'SIGTERM and a successor:',run(f'run/term.sh {V}'),'fsync of a buffered write:',E(os.fsync,F['grace']),flush=True)
os.pwrite(F['closed'],b'n'*4096,0); run(f'crash.sh {V}'); c=E(os.close,F['closed'])
r1=run(f'run/term.sh {V}'); late=os.open(f'{D}/closed',os.O_RDWR); 
print(V,'a crash, close:',c,'then a graceful hand-over, late read:',E(lambda:os.pread(late,1,0)),flush=True)
run(f'crash.sh {V} O'); run(f'crash.sh {V}'); print(V,'after a rollback to the release before and back: late (open before) fsync',E(os.fsync,late),flush=True)
warm.kill(); srv.kill()
