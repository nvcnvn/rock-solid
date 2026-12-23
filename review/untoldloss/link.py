# link.py V OTHER: another node links the file, this one removes the old name while its attributes are from before
import os,sys,subprocess,time,errno
V,X=sys.argv[1:3]; L='/home/user/lab'; D=f'{L}/{V}/l{os.getpid()}'; os.mkdir(D); DX=D.replace(f'/{V}/',f'/{X}/')
h=subprocess.Popen(['bash','-c',f'read x; {L}/$x >/dev/null; echo $?; read'],stdin=subprocess.PIPE,stdout=subprocess.PIPE,text=True)
w=subprocess.Popen(['python3',f'{L}/warm.py',D]); time.sleep(3); N=20; F=[]
for i in range(N):
    a=os.open(f'{D}/f{i}',os.O_RDWR|os.O_CREAT); os.pwrite(a,b'o'*8192,0); os.fsync(a); os.pwrite(a,b'n'*4096,4096); F.append(a)
w.kill(); h.stdin.write(f'crash.sh {V}\n'); h.stdin.flush(); assert h.stdout.readline().strip()=='0'
r={}
for i,a in enumerate(F):
    try: os.close(a)
    except OSError: pass
    os.stat(f'{DX}/f{i}'); os.stat(f'{D}/f{i}'); os.link(f'{DX}/f{i}',f'{DX}/g{i}'); os.unlink(f'{D}/f{i}')
    fd=os.open(f'{D}/g{i}',os.O_RDWR); out=[]
    for c in (lambda:os.pread(fd,1,4096),lambda:os.fsync(fd)):
        try: out.append(str(c()))
        except OSError as e: out.append(errno.errorcode[e.errno])
    r[tuple(out)]=r.get(tuple(out),0)+1
print(V,'(read, fsync) of the file under its other name:',r)
