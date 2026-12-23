# many.py V N: N open files each with an uncommitted write at the crash, all closed after; what the restart, a read, an open+close and a write+fsync of a clean file cost then
import os,sys,subprocess,time,resource,threading
V,N=sys.argv[1],int(sys.argv[2]); L='/home/user/lab'; D=f'{L}/{V}/m{os.getpid()}'; os.mkdir(D); resource.setrlimit(resource.RLIMIT_NOFILE,(N+500,max(N+500,resource.getrlimit(resource.RLIMIT_NOFILE)[1])))
h=subprocess.Popen(['bash','-c',f'while read x; do {L}/$x >/dev/null; echo $?; done'],stdin=subprocess.PIPE,stdout=subprocess.PIPE,text=True)
def run(c): h.stdin.write(c+'\n'); h.stdin.flush(); assert h.stdout.readline().strip()=='0'
c=os.open(f'{D}/clean',os.O_RDWR|os.O_CREAT); os.pwrite(c,b'c'*4096,0); os.fsync(c)
def cost():
    out=[]
    def med(f,k=40):
        t=[]
        for _ in range(k): a=time.perf_counter(); f(); t.append(time.perf_counter()-a)
        return round(sorted(t)[k//2]*1e6)
    def rd():
        f=os.open(f'{D}/clean',os.O_RDONLY|os.O_DIRECT); return f
    f=os.open(f'{D}/clean',os.O_RDONLY); g=os.open(f'{D}/clean',os.O_RDWR)
    def one(): os.posix_fadvise(f,0,0,os.POSIX_FADV_DONTNEED); os.pread(f,4096,0)
    def ws(): os.pwrite(g,b'd'*4096,0); os.fsync(g)
    def oc(): os.close(os.open(f'{D}/clean',os.O_RDONLY))
    r=dict(read_us=med(one),open_close_us=med(oc),write_fsync_us=med(ws)); os.close(f); os.close(g); return r
print(V,'no losses',cost(),flush=True); F=[None]*N; T=8
def mk(k):
    for i in range(k,N,T): F[i]=os.open(f'{D}/{i}',os.O_RDWR|os.O_CREAT); os.pwrite(F[i],b'a'*100,0); os.pwrite(F[i],b'b'*4096,100)
t=time.time(); th=[threading.Thread(target=mk,args=(k,)) for k in range(T)]; [x.start() for x in th]; [x.join() for x in th]; print(V,N,'files made in',round(time.time()-t,1),flush=True)
t=time.time(); run(f'crash.sh {V}'); os.fstat(c); os.stat(D+'/clean'); print(V,'crash to first answer',round(time.time()-t,2),'s',flush=True)
print(V,'all untold',cost(),flush=True)
bad=0; t=time.time()
for f in F:
    try: os.close(f)
    except OSError: bad+=1
print(V,bad,'closes told, in',round(time.time()-t,1),'s; all closed, no fsync',cost(),flush=True)
