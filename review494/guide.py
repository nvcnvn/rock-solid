import sys,subprocess; sys.path.insert(0,'/root/h')
from matrix import *
warm(); p=W+'/guide%d'%os.getpid(); w=os.open(p,os.O_RDWR|os.O_CREAT); os.pwrite(w,OLD,0); os.fsync(w); os.pwrite(w,NEW,0); crash()
i=os.stat(p).st_ino; rd=lambda:t(lambda:os.pread(os.open(p,0),10,0)); print('before',rd()); r=subprocess.run(['find',W,'-xdev','-inum',str(i),'-exec','sync','{}',';'],capture_output=True,text=True); print(r.returncode,r.stdout,r.stderr); print('after',rd(),'| the writer that stays open:',t(lambda:os.pread(w,10,0)),'its appends:',t(lambda:os.pwrite(w,b'x'*10,8192)),t(lambda:os.fdatasync(w)),t(lambda:os.pread(w,10,0)))
