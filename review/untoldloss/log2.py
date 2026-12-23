import os,sys,subprocess,time,errno
V=sys.argv[1]; L='/home/user/lab'; D=f'{L}/{V}/lg{os.getpid()}'; os.mkdir(D)
h=subprocess.Popen(['bash','-c',f'while read x; do {L}/$x >/dev/null 2>&1; echo $?; done'],stdin=subprocess.PIPE,stdout=subprocess.PIPE,text=True)
def run(c): h.stdin.write(c+'\n'); h.stdin.flush(); return h.stdout.readline().strip()
def sh(c): r=subprocess.run(c,shell=True,capture_output=True,text=True,cwd=D); return r.returncode,(r.stdout+r.stderr).strip()[-120:].replace('\n',' | ')
def E(f,*a):
    try: r=f(*a)
    except OSError as e: return errno.errorcode[e.errno]
    return 'ok' if r is None else r
subprocess.Popen(['bash','-c',f'{L}/warmbg.sh {D}']).wait()
lg=subprocess.Popen(['python3','-c',"import time\nf=open('app.log','a',buffering=1)\nwhile 1: f.write('line of a log\\n'); time.sleep(.005)"],cwd=D); time.sleep(4)
a=os.open(f'{D}/closed',os.O_RDWR|os.O_CREAT); os.pwrite(a,b'o'*8192,0); os.fsync(a); os.pwrite(a,b'n'*4096,0)
run(f'crash.sh {V}'); time.sleep(1); c=E(os.close,a)
print(V,'log rotated while its writer runs:',sh('mv app.log app.log.1 && gzip -k app.log.1; ls app.log*'),'| grep:',sh('grep -c line app.log.1'),flush=True)
lg.kill(); lg.wait(); print(V,'the writer ended; gzip again:',sh('gzip -kf app.log.1'),'| after sync:',sh('sync app.log.1; gzip -kf app.log.1 && echo gzip ok'),flush=True)
r=run(f'run/term.sh {V}'); l=os.open(f'{D}/closed',os.O_RDWR); print(V,'crash, close:',c,'; graceful hand-over',r,'; late read:',E(lambda:os.pread(l,1,0)),flush=True); os.close(l)
run(f'crash.sh {V} O'); run(f'crash.sh {V}'); l=os.open(f'{D}/closed',os.O_RDWR); print(V,'rolled back to the release before and forward: late fsync',E(os.fsync,l),flush=True)
run('warmoff.sh '+D)
