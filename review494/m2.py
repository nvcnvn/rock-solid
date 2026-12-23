import sys; sys.path.insert(0,'/root/h')
from matrix import *
def lossy2():
    warm()
    n[0]+=1; p=f'{W}/x{os.getpid()}_{n[0]}'
    w=os.open(p,os.O_RDWR|os.O_CREAT); os.pwrite(w,OLD,0); os.fsync(w)
    os.pwrite(w,NEW,0); return p,w
rd=lambda fd:(lambda:os.pread(fd,4096,0))
end=lambda fd:(lambda:os.lseek(fd,0,2))
print('== pure overwrite'); p,w=lossy2(); m=mmap.mmap(w,4096); a=m[0:1]; crash(); print('mapped page before any attr fetch',m[0:1]); late=os.open(p,os.O_RDWR)
print('writer',child(rd(w)),'late',child(rd(late)),'mapped page now:',child(lambda:m[0:1])); print('END',child(end(late)))
print('fsync late',t(lambda:os.fsync(late)),'late reads',child(rd(late)),'writer',child(rd(w)),'mapped',child(lambda:m[0:1]))
nw=os.open(p,os.O_RDONLY); print('MAP_PRIVATE by new:',child(mm(nw,mmap.MAP_PRIVATE)),'| then writer read',child(rd(w)),'| writer map',child(mm(w,mmap.MAP_SHARED)),'| its old mapping',child(lambda:m[0:1]))
print('== unlink: handle opened after loss, another removes the name'); p,w=lossy2(); crash(); late=os.open(p,os.O_RDWR); print('before',child(rd(late)),child(end(late))); os.unlink(p); print('after unlink: late',child(rd(late)),child(end(late)),'writer',child(rd(w)),'fsync late',t(lambda:os.fsync(late)),'fsync writer',t(lambda:os.fsync(w)))
print('== rename over'); p,w=lossy2(); crash(); late=os.open(p,os.O_RDWR); q=p+'n'; os.close(os.open(q,os.O_CREAT|os.O_WRONLY)); os.rename(q,p); print('after rename over: late',child(rd(late)),'fsync late',t(lambda:os.fsync(late)))
print('== hard link kept'); p,w=lossy2(); os.link(p,p+'l'); os.pwrite(w,NEW,0); crash(); late=os.open(p,os.O_RDWR); os.unlink(p); print('one name left: late',child(rd(late)),'by name',child(lambda:os.pread(os.open(p+'l',0),10,0)))
print('== O_APPEND, extending loss'); p,w=lossy(); crash(); os.stat(p); ap=os.open(p,os.O_WRONLY|os.O_APPEND); print('append write',t(lambda:os.write(ap,b'A'*100)),'pos',t(lambda:os.lseek(ap,0,1)),'stat',os.stat(p).st_size,'close',t(lambda:os.close(ap)))
print('== truncate then write'); p,w=lossy2(); crash(); late=os.open(p,os.O_RDWR); print('cut 4096',t(lambda:os.ftruncate(late,4096)),'read',child(rd(late)),'write',t(lambda:os.pwrite(late,b'X'*4096,0)),'read',child(rd(late)),'END',child(end(late))); print('cut 0',t(lambda:os.ftruncate(late,0)),'write',t(lambda:os.pwrite(late,b'X'*4096,0)),'late',child(rd(late)),'writer',child(rd(w)),'fsync late',t(lambda:os.fsync(late)),'fsync writer',t(lambda:os.fsync(w)))
print('== sync, syncfs, fdatasync'); p,w=lossy2(); crash(); late=os.open(p,os.O_RDWR); os.sync(); print('sync ->',child(rd(late)),'syncfs',libc.syncfs(late),child(rd(late)),'fdatasync',t(lambda:os.fdatasync(late)),child(rd(late)))
print('== close by dup, reopen'); os.close(os.dup(w)); z=os.open(p,0); print('reopened',child(rd(z)),'writer after dup close',child(rd(w)),'fsync',t(lambda:os.fsync(w)),child(rd(w)))
print('== O_SYNC late'); p,w=lossy2(); crash(); os_=os.open(p,os.O_RDWR|os.O_SYNC); print('write',t(lambda:os.pwrite(os_,b'S'*4096,4096)),'then read',child(rd(os_)),'other late',child(rd(os.open(p,0))))
