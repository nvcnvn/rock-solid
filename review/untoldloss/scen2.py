# scen2.py V OTHERMOUNT: second set; files made and lost in one crash, then per-group steps with further crashes. Uses crash.sh through a helper.
import os,sys,subprocess,time,errno
V,X=sys.argv[1],sys.argv[2]; L='/home/user/lab'; D=f'{L}/{V}/z{os.getpid()}'; os.mkdir(D); DX=D.replace(f'/{V}/',f'/{X}/')
h=subprocess.Popen(['bash','-c',f'while read x; do {L}/$x >/dev/null 2>>{L}/run/err; echo $?; done'],stdin=subprocess.PIPE,stdout=subprocess.PIPE,text=True)
def run(c): h.stdin.write(c+'\n'); h.stdin.flush(); r=h.stdout.readline().strip(); assert r=='0',(c,r)
def E(f,*a):
    try: r=f(*a)
    except OSError as e: return errno.errorcode[e.errno]
    return (chr(r[0]) if r else 'eof') if isinstance(r,bytes) else 'ok'
O,N=b'o'*4096,b'n'*4096
p=lambda n:f'{D}/{n}'
def mk(n,write=True):
    fd=os.open(p(n),os.O_RDWR|os.O_CREAT,0o644); os.pwrite(fd,O+O,0); os.fsync(fd)
    if write: os.pwrite(fd,N,4096)
    return fd
late=lambda n:os.open(p(n),os.O_RDWR)
fs=lambda fd:E(os.fsync,fd)
rd=lambda n:E(lambda:os.pread(late(n),4096,0))
say=lambda n,**k:print(f'{V} {n:22}',' '.join(f'{a}={b}' for a,b in k.items()),flush=True)
def warm():
    w=subprocess.Popen(['python3',f'{L}/warm.py',D]); time.sleep(3); return w
w=warm()
F={n:mk(n) for n in ['twice','twice_open','twice_told','link','xunlink','uring','rename_over','dupflush','readflush','trunc_other','up1','down1','rewrite_other']}
rn=mk('repl',False)
d=os.dup(F['dupflush']); os.close(d)                 # a FLUSH commits it: nothing to lose
os.pread(os.open(p('readflush'),os.O_RDONLY|os.O_DIRECT) if 0 else F['readflush'],4096,0)
w.kill(); run(f'crash.sh {V}')
say('dupflush',late=fs(late('dupflush')),note='nothing was lost'); 
say('uring',cqes=subprocess.run([f'{L}/uring',p('uring')],capture_output=True,text=True,close_fds=False).stdout.strip())
os.link(DX+'/link',DX+'/link2'); os.unlink(p('link')); say('link_by_other_node',late=fs(late('link2')))
os.unlink(DX+'/xunlink'); say('unlinked_by_other',writer=fs(F['xunlink']))
os.rename(p('repl'),p('rename_over')); say('rename_over',late=fs(late('rename_over')),writer=fs(F['rename_over']))
fx=os.open(DX+'/rewrite_other',os.O_RDWR); os.pwrite(fx,O+N,0); os.fsync(fx); os.close(fx); say('rewritten_on_other',read=rd('rewrite_other'),late=fs(late('rewrite_other')))
fx=os.open(DX+'/trunc_other',os.O_RDWR|os.O_TRUNC); os.pwrite(fx,N+N,0); os.fsync(fx); os.close(fx); say('truncated_on_other',read=rd('trunc_other'),late=fs(late('trunc_other')))
b=late('twice_open'); r=fs(late('twice_told'))
run(f'crash.sh {V}')
say('second crash',late=fs(late('twice')),opened_between=fs(b),told_before=r,told_after=fs(late('twice_told')),told_writer=fs(F['twice_told']))
# rollback to the release before and forward again, by crash
run(f'crash.sh {V} O'); run(f'crash.sh {V}')
say('rollback and forward',late=fs(late('down1')),writer=fs(F['down1']))
