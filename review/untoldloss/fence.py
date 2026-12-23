# fence.py V: the daemon is stopped past its lease, so the control plane fences its session; then who hears
import os,sys,subprocess,time,errno,signal
V=sys.argv[1]; L='/home/user/lab'; D=f'{L}/{V}/x{os.getpid()}'; os.mkdir(D)
def E(f,*a):
    try: r=f(*a)
    except OSError as e: return errno.errorcode[e.errno]
    return chr(r[0]) if isinstance(r,bytes) and r else 'ok'
w=subprocess.Popen(['python3',f'{L}/warm.py',D]); time.sleep(3); F={}
for n in 'abc':
    F[n]=os.open(f'{D}/{n}',os.O_RDWR|os.O_CREAT); os.pwrite(F[n],b'o'*8192,0); os.fsync(F[n]); os.pwrite(F[n],b'n'*4096,0)
pid=int(open(f'{L}/run/{V}.pid').read()); os.kill(pid,signal.SIGSTOP); w.kill(); time.sleep(25); os.kill(pid,signal.SIGCONT); time.sleep(4)
late=lambda n:os.open(f'{D}/{n}',os.O_RDWR)
b=late('a'); print(V,'fence a: late read',E(os.pread,b,1,0),'late fsync',E(os.fsync,b),'late read',E(os.pread,b,1,0),'writer fsync',E(os.fsync,F['a']),'third',E(os.fsync,late('a')))
print(V,'fence b: writer fsync',E(os.fsync,F['b']),'then late read',E(os.pread,late('b'),1,0),'late fsync',E(os.fsync,late('b')))
print(V,'fence c: writer close',E(os.close,F['c']),'late read',E(os.pread,late('c'),1,0),'late fsync',E(os.fsync,late('c')),'again',E(os.fsync,late('c')))
