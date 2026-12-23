import sys; sys.path.insert(0,'/root/h')
from matrix import *
def lossy2():
    warm(); n[0]+=1; p=f'{W}/q{os.getpid()}_{n[0]}'
    w=os.open(p,os.O_RDWR|os.O_CREAT); os.pwrite(w,OLD,0); os.fsync(w); os.pwrite(w,NEW,0); return p,w
fs=lambda fd:t(lambda:os.fsync(fd)); rd=lambda fd:t(lambda:os.pread(fd,4096,0))
p,w=lossy2(); crash(); crash(); L=os.open(p,0); print('two crashes before any report: writer',fs(w),fs(w),'late',fs(L),fs(L),'then new',fs(os.open(p,0)))
p,w=lossy2(); crash(); a,b=os.open(p,0),os.open(p,0); print('a reports',fs(a),end=' '); crash(); print('crash after report: b read',rd(b),'b',fs(b),fs(b),'a again',fs(a),'a reads',rd(a),'writer read',rd(w),fs(w),fs(w),'new',fs(os.open(p,0)))
p,w=lossy2(); crash(); a,b=os.open(p,0),os.open(p,0)
import threading
res=[]; th=[threading.Thread(target=lambda fd=fd:res.append((fd==w,fs(fd)))) for fd in (a,b,w)]; [x.start() for x in th]; crash(); [x.join() for x in th]
print('crash during three fsyncs',res,'again',fs(a),fs(b),fs(w),'reads',rd(a),rd(b),rd(w))
p,w=lossy2(); crash(); print('writer writes after the loss',os.pwrite(w,NEW,0)); L=os.open(p,0); print('fsync by late',fs(L)); crash(); print('second loss: late',rd(L),fs(L),'writer',fs(w),fs(w),'new',fs(os.open(p,0)),rd(os.open(p,0)))
print('300 fsyncs of late handles racing 6 crashes: a clean fsync before any report?')
bad=0; told=0
for k in range(6):
    p,w=lossy2(); crash(); hs=[os.open(p,0) for _ in range(50)]; res={}
    th=[threading.Thread(target=lambda i=i,fd=fd:res.__setitem__(i,(fs(fd),fs(fd)))) for i,fd in enumerate(hs)]; [x.start() for x in th]; crash(); [x.join() for x in th]
    bad+=sum(v[0]=='None' for v in res.values()); told+=sum(v[0]=='EIO' and v[1]=='EIO' for v in res.values()); [os.close(x) for x in hs+[w]]
print('never told',bad,'told twice',told)
