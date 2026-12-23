# combo.py TREE i,j,k: applies the named mutants of mut.py together
import sys,re
src=open('/home/user/lab/mut.py').read(); ns={}
exec("S='internal/fsclient/'; F='internal/frontend/fuse/'; K='';U=''\n"+src[src.index('M=['):src.index('\n]\n')+3],ns)
for i in map(int,sys.argv[2].split(',')):
    name,f,old,new,_=ns['M'][i]; p=f'{sys.argv[1]}/{f}'; s=open(p).read(); assert s.count(old)==1,(i,name,s.count(old)); open(p,'w').write(s.replace(old,new)); print('applied',i,name)
