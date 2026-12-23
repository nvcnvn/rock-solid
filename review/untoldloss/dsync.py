# dsync.py V OTHER: is a synchronous write through a handle opened beside an untold loss durable once write() returned?
import os,sys,subprocess,time,ctypes,errno
V,X=sys.argv[1:3]; L='/home/user/lab'; D=f'{L}/{V}/y{os.getpid()}'; os.mkdir(D); DX=D.replace(f'/{V}/',f'/{X}/')
libc=ctypes.CDLL(None,use_errno=True)
class iov(ctypes.Structure): _fields_=[('b',ctypes.c_char_p),('l',ctypes.c_size_t)]
def rwf2(fd,b):
    v=iov(b,len(b)); r=libc.pwritev2(fd,ctypes.byref(v),1,ctypes.c_long(0),2)
    if r<0: raise OSError(ctypes.get_errno(),'')
h=subprocess.Popen(['bash','-c',f'while read x; do {L}/$x >/dev/null; echo $?; done'],stdin=subprocess.PIPE,stdout=subprocess.PIPE,text=True)
def run(c): h.stdin.write(c+'\n'); h.stdin.flush(); assert h.stdout.readline().strip()=='0'
def E(f,*a):
    try: f(*a); return 'ok'
    except OSError as e: return errno.errorcode[e.errno]
F={}
def warm(): w=subprocess.Popen(['python3',f'{L}/warm.py',D]); time.sleep(3); return w
w=warm()
for n in ['O_DSYNC','O_SYNC','RWF_DSYNC','plain']:
    a=os.open(f'{D}/{n}',os.O_RDWR|os.O_CREAT); os.pwrite(a,b'o'*8192,0); os.fsync(a); os.pwrite(a,b'n'*4096,4096); F[n]=a
w.kill(); run(f'crash.sh {V}'); run('warmbg.sh '+D); time.sleep(6); R={}
for n in list(F):
    b=os.open(f'{D}/{n}',os.O_RDWR|getattr(os,n,0)); f=(lambda: rwf2(b,b'S'*4096)) if n=='RWF_DSYNC' else (lambda: os.pwrite(b,b'S'*4096,0))
    R[n]=[E(f),E(f)]; F[n+'b']=b
run('warmoff.sh '+D); run(f'crash.sh {V}')
for n in R: print(V,n,'writes',R[n],'after a crash another node reads',os.pread(os.open(f'{DX}/{n}',os.O_RDONLY),1,0))
