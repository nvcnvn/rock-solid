#!/usr/bin/env python3
# real.py BINARY BASEPORT: a cluster on this machine; each call is cut off by its daemon's death between
# its Txn and its answer, and other processes of the node write while the next daemon holds the record's answer.
import os,sys,subprocess,threading,time,mmap,shutil,signal,ctypes,tempfile
rs,port=sys.argv[1],int(sys.argv[2])
work=tempfile.mkdtemp(prefix='real-',dir=os.path.dirname(os.path.abspath(sys.argv[0])))
hook=work+'/hook'; os.mkdir(hook); ps={}
ctl=f'1=127.0.0.1:{port}'; st=f'2=127.0.0.1:{port+10}'
def start(n,*a,env=None):
    f=open(f'{work}/{n}.log','ab'); ps[n]=subprocess.Popen([rs,*a],stdout=f,stderr=f,env={**os.environ,**(env or {})})
def until(f,what,t=25):
    e=time.time()+t
    while time.time()<e:
        if f(): return
        for n in('ctl','st','b'):
            if n in ps and ps[n].poll() is not None: raise SystemExit(n+' died: '+open(f'{work}/{n}.log').read()[-600:])
        time.sleep(.05)
    raise SystemExit(f'timed out: {what}, see {work}')
def client(n,node,env=None):
    start(n,'node','-node',str(node),'-role','client','-ctl',ctl,'-listen',f'127.0.0.1:{port+10*node}','-peers',st,'-admin',f'127.0.0.1:{port+10*node+6}','-recorder=','-holder',f'{work}/{n}.sock','-mount',f'1:{work}/{n}',env=env)
def touch(p): open(p,'w').close()
libc=ctypes.CDLL(None,use_errno=True)
def falloc(fd,off,n):
    if libc.fallocate(fd,0,ctypes.c_long(off),ctypes.c_long(n)): raise OSError(ctypes.get_errno(),'fallocate')
signal.signal(signal.SIGTERM,lambda*a:sys.exit('killed'))
try:
    with open(work+'/disk','wb') as f: os.posix_fallocate(f.fileno(),0,2<<30)
    start('ctl','ctl','-node','1','-voters',ctl,'-disk',work+'/ctl','-format','-disk-bytes',str(512<<20),'-max-replay-bytes',str(64<<20),'-admin',f'127.0.0.1:{port+6}','-recorder=')
    start('st','node','-node','2','-ctl',ctl,'-listen',st[2:],'-device',work+'/disk','-admin',f'127.0.0.1:{port+16}','-recorder=')
    until(lambda:subprocess.run([rs,'pool','1','-ctl',ctl,'-replicas','1','-min-live','1','-failure-domain','disk','-pg-count','8','-timeout','5s'],capture_output=True).returncode==0,'pool',40)
    r=subprocess.run([rs,'volume','create','-pool','1','-size','1073741824','-ctl',ctl,'-peers',st,'-timeout','60s'],capture_output=True,text=True); assert r.returncode==0,r
    for n in 'ab': os.mkdir(f'{work}/{n}'); start('h'+n,'holder','--socket',f'{work}/{n}.sock')
    time.sleep(.5); env={'RS_REVIEW_DIR':hook}
    client('a',5,env); client('b',6)
    until(lambda:os.path.ismount(work+'/a') and os.path.ismount(work+'/b'),'mounts')
    A,B=work+'/a/',work+'/b/'
    P=4096
    pre_src="import os,sys,mmap,ctypes\nP=4096;p=sys.argv[1]\nlibc=ctypes.CDLL(None)\ndef W(fd,q): os.pwrite(fd,b'D'*100,q); print('pwrite',flush=True); os.fsync(fd); print('fsync',flush=True)\n"
    calls={
     'truncate':"os.truncate(p,P+100)",
     'ftruncate':"fd=os.open(p,os.O_RDWR);os.ftruncate(fd,P+100)",
     'truncate up':"os.truncate(p,3*P)",
     'fallocate':"fd=os.open(p,os.O_RDWR);assert libc.fallocate(fd,0,ctypes.c_long(0),ctypes.c_long(3*P))==0",
     'open O_CREAT|O_TRUNC':"os.open(p,os.O_RDWR|os.O_CREAT|os.O_TRUNC)",
    }
    bad=0
    for name,call in calls.items():
        f=name.replace(' ','_').replace('|','_')
        with open(B+f,'wb') as x: x.write(b'1'*(2*P)); x.flush(); os.fsync(x.fileno())
        opens=name.startswith('open'); run={}
        def go(k,src,ready=False):
            run[k]=subprocess.Popen([sys.executable,'-c',pre_src+src+"\nprint('returned',flush=True)",A+f],stdin=subprocess.PIPE,stdout=open(f'{work}/{k}.out','w'),stderr=subprocess.STDOUT)
        def out(k): return open(f'{work}/{k}.out').read().split('\n')[:-1]
        if not opens:
            go('mapping',"fd=os.open(p,os.O_RDWR);m=mmap.mmap(fd,2*P);assert m[:1]==b'1';print('mapped',flush=True);sys.stdin.readline();m[10:20]=b'M'*10;print('stored',flush=True);r=libc.sync_file_range(fd,ctypes.c_long(0),ctypes.c_long(P),7);print('page written out' if r==0 else 'sync_file_range failed',flush=True);m.flush(0,P);print('msync',flush=True)")
            until(lambda:'mapped' in out('mapping'),'the mapping')
        touch(hook+'/killsend'); go('call',call)
        until(lambda:ps['a'].poll() is not None,name+': the daemon dies')
        assert out('call')==[],out('call')
        touch(hook+'/hold'); client('a',5,env)
        until(lambda:os.path.exists(hook+'/held') or 'returned' in out('call'),name+': the resend is held')
        held=open(hook+'/held').read() if os.path.exists(hook+'/held') else 'no (asked for no record)'
        go('descriptor',"fd=os.open(p,os.O_RDWR);W(fd,%d)"%(0 if opens else 2*P+50))
        if not opens: run['mapping'].stdin.write(b'\n'); run['mapping'].stdin.flush()
        time.sleep(3)
        early={k:out(k) for k in run}
        os.remove(hook+'/hold')
        if os.path.exists(hook+'/held'): os.remove(hook+'/held')
        e=time.time()+20
        while any(p.poll() is None for p in run.values()) and time.time()<e:
            subprocess.Popen(['stat','-f',work+'/a'],stdout=subprocess.DEVNULL); time.sleep(.2)
        done={k:('ok' if p.poll()==0 else 'hung' if p.poll() is None else out(k)[-1]) for k,p in run.items()}
        a=open(A+f,'rb').read(); time.sleep(1.2); b=open(B+f,'rb').read()
        def sh(x):
            o=[]; i=0
            while i<len(x):
                j=i
                while j<len(x) and x[j]==x[i]: j+=1
                o.append(f'{chr(x[i]) if x[i] else "0"}*{j-i}'); i=j
            return ' '.join(o) or 'empty'
        w=bytearray(b'1'*2*P)
        if opens: exp={b'D'*100}
        else:
            w[10:20]=b'M'*10
            def cut(x,n): return bytes(x[:n])+bytes(max(0,n-len(x)))
            n=P+100 if name in('truncate','ftruncate') else 3*P
            y=bytearray(cut(w,n)); y=bytearray(cut(y,max(n,2*P+150))); y[2*P+50:2*P+150]=b'D'*100; exp={bytes(y)}
        ok=a==b and a in exp and all(v=='ok' for v in done.values())
        bad+=not ok
        print(('ok  ' if ok else 'BAD ')+name,'| held:',held,'| returned before the answer:',early,'| errors:',{k:v for k,v in done.items() if v!='ok'},'\n     a:',sh(a),'\n     b:',sh(b),flush=True)
    print('bad:',bad)
finally:
    for n in 'ab': subprocess.run(['umount','-l',f'{work}/{n}'],capture_output=True)
    for p in ps.values():
        if p.poll() is None: p.kill()
        p.wait()
    if '--keep' not in sys.argv: os.remove(work+'/disk') if os.path.exists(work+'/disk') else None
