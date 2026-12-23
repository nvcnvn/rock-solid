import os,mmap,errno,subprocess,sys,ctypes,signal
W='/root/h/w/mnt'; n=[0]
libc=ctypes.CDLL(None,use_errno=True)
def crash():
    open('/root/h/c1','w').write('x\n'); assert open('/root/h/c2').read()
OLD=b'O'*8192; NEW=b'N'*8192
import time
def warm():
    import urllib.request,json
    for _ in range(150):
        try:
            g=json.load(urllib.request.build_opener(urllib.request.ProxyHandler({})).open('http://127.0.0.1:24123/facts',timeout=2))['session']['grants']
            if g and g[0]['grant_blocks']-g[0]['buffered_blocks']>300: return
        except Exception as e: pass
        time.sleep(.1)
    print('NO GRANT')
def lossy(grow=True):
    warm()
    n[0]+=1; p=f'{W}/m{os.getpid()}_{n[0]}'
    w=os.open(p,os.O_RDWR|os.O_CREAT); os.pwrite(w,OLD,0); os.fsync(w)
    os.pwrite(w,NEW,0)
    if grow: os.pwrite(w,NEW,8192)
    return p,w
def t(f):
    try: r=f()
    except OSError as e: return errno.errorcode[e.errno]
    if isinstance(r,bytes): return f'{len(r)}b {r[:1]!r}'
    return repr(r)
def child(f):   # isolates SIGBUS
    r,w=os.pipe(); pid=os.fork()
    if pid==0:
        try: os.write(w,t(f).encode())
        finally: os._exit(0)
    os.close(w); s=os.read(r,1000).decode(); _,st=os.waitpid(pid,0); os.close(r)
    return s or signal.Signals(os.WTERMSIG(st)).name
def mm(fd,flags,ln=4096):
    def g():
        m=mmap.mmap(fd,ln,flags=flags,prot=mmap.PROT_READ); return m[0:10]
    return g
def odirect(p):
    def g():
        fd=os.open(p,os.O_RDONLY|os.O_DIRECT); b=mmap.mmap(-1,4096); k=os.preadv(fd,[b],0); os.close(fd); return bytes(b[:k])
    return g
def splice(fd):
    def g():
        r,w=os.pipe(); k=os.splice(fd,w,4096,offset_src=0); return os.read(r,k) if k else b''
    return g
def sendf(fd):
    def g():
        o=os.open('/tmp/sf',os.O_RDWR|os.O_CREAT|os.O_TRUNC); k=os.sendfile(o,fd,0,4096); return os.pread(o,k,0)
    return g
def cfr(fd,dst):
    def g():
        o=os.open(dst,os.O_RDWR|os.O_CREAT|os.O_TRUNC); k=os.copy_file_range(fd,o,4096,0,0); return os.pread(o,4096,0) if k else b''
    return g
def probes(p,fd):
    return dict(read=lambda:os.pread(fd,4096,0),seqread=lambda:(os.lseek(fd,0,0),os.read(fd,65536))[1],
     mapshared=mm(fd,mmap.MAP_SHARED),mappriv=mm(fd,mmap.MAP_PRIVATE),odirect=odirect(p),splice=splice(fd),sendfile=sendf(fd),cfr=cfr(fd,p+'.c'),
     END=lambda:os.lseek(fd,0,2),DATA=lambda:os.lseek(fd,0,3),HOLE=lambda:os.lseek(fd,0,4),
     readahead=lambda:libc.readahead(fd,ctypes.c_long(0),8192),
     procfd=lambda:os.pread(os.open(f'/proc/self/fd/{fd}',os.O_RDONLY),4096,0),dup=lambda:os.pread(os.dup(fd),4096,0),
     fadvise=lambda:os.posix_fadvise(fd,0,8192,os.POSIX_FADV_WILLNEED),
     fstat=lambda:os.fstat(fd).st_size,ENDafterstat=lambda:(os.stat(p),os.lseek(fd,0,2))[1],readpastEOF=lambda:os.pread(fd,100,16384),readlost=lambda:os.pread(fd,100,8192))
def show(title,p,fd):
    print(f'{title}:'); print('   ',' | '.join(f'{k}={child(f)}' for k,f in probes(p,fd).items()),flush=True)
if __name__=='__main__':
    p,w=lossy(); r0=os.open(p,os.O_RDONLY); crash()
    late=os.open(p,os.O_RDWR); late2=os.open(p,os.O_RDONLY)
    show('A unreported, writer handle (before crash)',p,w); show('A unreported, reader from before crash',p,r0); show('A unreported, late handle',p,late)
    s=os.open(p,os.O_RDONLY); print('fsync by s:',t(lambda:os.fsync(s)),'again',t(lambda:os.fsync(s)))
    show('B reported by s: late2 (opened between)',p,late2); show('B writer handle',p,w); show('B reader from before',p,r0)
    show('B s itself',p,s); new=os.open(p,os.O_RDWR); show('B opened after',p,new)
    show('B late2 again after new handle read and mapped private',p,late2)
    show('B writer again',p,w); show('B r0 again',p,r0)
    print('fsyncs: ',[t(lambda:os.fsync(x)) for x in (late,late2,w,r0)]); show('C all told: writer',p,w); show('C late2',p,late2)
