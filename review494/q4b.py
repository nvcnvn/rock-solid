import sys; sys.path.insert(0,'/root/h')
from matrix import *
import threading,subprocess
B='/root/h/bind'; os.makedirs(B,exist_ok=True); subprocess.run(['mount','--bind',W,B],check=True)
def lossy2(mapped=False):
    warm(); n[0]+=1; p=f'{W}/r{os.getpid()}_{n[0]}'
    w=os.open(p,os.O_RDWR|os.O_CREAT); os.pwrite(w,OLD,0); os.fsync(w); m=None
    if mapped: m=mmap.mmap(w,8192); m[0:1],m[4096:4097]
    os.pwrite(w,NEW,0); return p,w,m
fs=lambda fd:t(lambda:os.fsync(fd)); rd=lambda fd:child(lambda:os.pread(fd,4096,0))
p,w,m=lossy2(True); crash(); print('mapped page, no fetch since:',m[0:1]); os.stat(p); print('after a stat:',child(lambda:m[0:1]))
s=os.open(p,0); late=os.open(p,0); print('s fsync',fs(s)); print('mapped after another\'s report',child(lambda:m[0:1]),'late',rd(late))
nw=os.open(p,0); print('new MAP_PRIVATE',child(mm(nw,mmap.MAP_PRIVATE)),'-> untold old mapping:',child(lambda:m[0:1]),'untold late MAP_PRIVATE',child(mm(late,mmap.MAP_PRIVATE)),'untold late read',rd(late),'writer read',rd(w))
p,w,m=lossy2(); crash(); q=B+'/'+os.path.basename(p); print('bind mount: read',t(lambda:os.pread(os.open(q,0),4096,0)),'fsync',fs(os.open(q,0)),'then by first',t(lambda:os.pread(os.open(p,0),4096,0)))
subprocess.run(['umount',B])
bad=told=0
for k in range(6):
    p,w,m=lossy2(); crash(); hs=[os.open(p,0) for _ in range(50)]; res={}
    th=[threading.Thread(target=lambda i=i,fd=fd:res.__setitem__(i,(fs(fd),fs(fd)))) for i,fd in enumerate(hs)]; [x.start() for x in th]; crash(); [x.join() for x in th]
    bad+=sum(v[0]=='None' for v in res.values()); told+=sum(v==('EIO','EIO') for v in res.values())
    for x in hs+[w]: t(lambda:os.close(x))
print('300 late handles racing 6 crashes: never told',bad,', told twice',told)
