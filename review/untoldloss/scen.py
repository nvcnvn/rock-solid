#!/usr/bin/env python3
# scen.py DIR LOSE-COMMAND: who hears of a lost write. All set-ups, one loss, then every scenario's calls.
import os, sys, errno, mmap, ctypes, subprocess
D, LOSE = sys.argv[1], sys.argv[2]
only = sys.argv[3:] 
libc = ctypes.CDLL(None, use_errno=True)
OLD, NEW = b'o'*4096, b'n'*4096
R, W, C = os.O_RDONLY, os.O_RDWR, os.O_CREAT
def E(f, *a):
    try: r = f(*a)
    except OSError as e: return errno.errorcode[e.errno]
    if isinstance(r, bytes): return (chr(r[0])+str(len(r))) if r else 'eof'
    return 'ok'
def p(n): return f'{D}/{n}'
def mk(n, flags=W):
    fd = os.open(p(n), flags|C, 0o644); os.pwrite(fd, OLD if 'e4' in D else OLD+OLD, 0); os.fsync(fd); os.pwrite(fd, NEW, 4096); return fd
fs = lambda fd: E(os.fsync, fd)
rd = lambda fd: E(os.pread, fd, 4096, 0)
def late(n, flags=W): return os.open(p(n), flags)
S = {}
def scen(f): S[f.__name__] = f; return f
@scen
def late_first():
    a = mk('late_first'); yield; b = late('late_first'); return dict(b=fs(b), b2=fs(b), a=fs(a), a2=fs(a), third=fs(late('late_first')))
@scen
def writer_first():
    a = mk('writer_first'); yield; b = late('writer_first'); return dict(a=fs(a), b=fs(b), third=fs(late('writer_first')))
@scen
def close_then_late():
    a = mk('ctl'); yield; r = dict(close=E(os.close, a)); b = late('ctl'); r.update(late=fs(b), late_close=E(os.close, b), third=fs(late('ctl'))); return r
@scen
def dup_close():
    a = mk('dup'); d = os.dup(a); yield; return dict(dup_close=E(os.close, d), fsync=fs(a), again=fs(a))
@scen
def fork_exit():
    a = mk('fork'); yield
    pid = os.fork()
    if pid == 0: os._exit(0)
    os.waitpid(pid, 0); return dict(after_child_exit=fs(a), again=fs(a))
@scen
def readonly_late():
    a = mk('ro'); os.close(os.dup(a)) if 0 else None; yield; b = late('ro', R); return dict(ro=fs(b), a=fs(a))
@scen
def fdatasync_late():
    a = mk('fds'); yield; return dict(b=E(os.fdatasync, late('fds')), third=fs(late('fds')))
@scen
def readers():
    a = mk('readers'); o = late('readers', R); yield; b = late('readers', R)
    r = dict(opened_before=rd(o), late=rd(b), late_lost=E(os.pread, b, 4096, 4096).replace(chr(0),'0'), writer=rd(a), b_fsync=fs(b), late_after=rd(b), new_after=rd(late('readers', R)), before_after=rd(o), writer_after=rd(a))
    r.update(a_fsync=fs(a), o_fsync=fs(o), all_told=rd(o)); return r
@scen
def renamed():
    a = mk('rn1'); yield; os.rename(p('rn1'), p('rn2')); return dict(late=fs(late('rn2')))
@scen
def hardlink():
    a = mk('hl1'); os.link(p('hl1'), p('hl2')); yield; os.unlink(p('hl1')); return dict(late=fs(late('hl2')))
@scen
def unlinked_open():
    a = mk('ul'); yield; os.unlink(p('ul')); b = os.open(f'/proc/self/fd/{a}', W) if os.path.exists(f'/proc/self/fd/{a}') or 1 else None
    return dict(procfd=fs(b), a=fs(a))
@scen
def trunc0_rewrite():
    a = mk('t0'); yield; os.truncate(p('t0'), 0); b = late('t0'); os.pwrite(b, OLD, 0); r = dict(b=fs(b), third=fs(late('t0')), a=fs(a)); return r
@scen
def otrunc_rewrite():
    a = mk('ot'); yield; b = os.open(p('ot'), W|os.O_TRUNC); os.pwrite(b, OLD, 0); return dict(b=fs(b), a=fs(a))
@scen
def cut_part():
    a = mk('cp'); yield; os.truncate(p('cp'), 100); b = late('cp'); return dict(read=E(os.pread,b,4096,0), b=fs(b), a=fs(a))
@scen
def rewritten_whole():
    a = mk('rw'); yield; b = late('rw'); os.pwrite(b, OLD+NEW, 0); return dict(read=rd(b), b=fs(b), b2=fs(b), read2=rd(b))
@scen
def dropcache():
    a = mk('dc'); yield; r = dict(close=E(os.close, a)); open('/proc/sys/vm/drop_caches','w').write('3'); r['late'] = fs(late('dc')); return r
@scen
def syncfs_late():
    a = mk('sfs'); d = os.open(D, R); yield
    r = dict(syncfs=E(lambda: chk(libc.syncfs(d)))); r['syncfs2'] = E(lambda: chk(libc.syncfs(d))); r['late'] = fs(late('sfs')); return r
class iov(ctypes.Structure): _fields_=[('b',ctypes.c_char_p),('l',ctypes.c_size_t)]
def rwf2(fd,b):
    v=iov(b,len(b)); r=libc.pwritev2(fd,ctypes.byref(v),1,ctypes.c_long(0),2)
    if r<0: raise OSError(ctypes.get_errno(),'')
def chk(r):
    if r: e = ctypes.get_errno(); raise OSError(e, '')
@scen
def sync2():
    a = mk('s2'); yield; os.sync(); return dict(late=fs(late('s2')))
@scen
def msync_late():
    a = mk('ms'); m0 = late('ms'); yield; b = late('ms')
    try: m = mmap.mmap(b, 4096, mmap.MAP_SHARED)
    except OSError as e: return dict(mmap=errno.errorcode[e.errno], fsync=fs(b))
    return dict(msync=E(m.flush), fsync=fs(b))
@scen
def msync_closed():
    a = mk('mc'); yield; c = E(os.close, a); b = late('mc')
    try: m = mmap.mmap(b, 4096, mmap.MAP_SHARED)
    except OSError as e: return dict(close=c, mmap=errno.errorcode[e.errno], fsync=fs(b))
    return dict(close=c, msync=E(m.flush), fsync=fs(b))
@scen
def osync_write():
    a = mk('os'); yield; b = late('os', W|os.O_SYNC); return dict(write=E(os.pwrite, b, NEW, 0), write2=E(os.pwrite, b, NEW, 0), third=fs(late('os')))
@scen
def odsync_write():
    a = mk('ods'); yield; b = late('ods', W|os.O_DSYNC); return dict(write=E(os.pwrite, b, NEW, 0), write2=E(os.pwrite, b, NEW, 0))
@scen
def rwf_dsync():
    a = mk('rwf'); yield; b = late('rwf'); return dict(write=E(rwf2, b, NEW), write2=E(rwf2, b, NEW), fsync=fs(b))
@scen
def sfr():
    a = mk('sfr'); yield; b = late('sfr'); return dict(sync_file_range=E(lambda: chk(libc.sync_file_range(b, ctypes.c_long(0), ctypes.c_long(0), 7))), fsync=fs(b))
@scen
def closed_before():
    a = mk('cb'); c = E(os.close, a); yield; b = late('cb'); return dict(close_before=c, read=rd(b), fsync=fs(b))
@scen
def synced_before():
    a = mk('sb'); c = fs(a); yield; b = late('sb'); return dict(fsync_before=c, read=rd(b), late=fs(b), a=fs(a))
@scen
def opened_before_other():
    a = mk('obo'); o = late('obo'); yield; return dict(o=fs(o), o2=fs(o), a=fs(a), third=fs(late('obo')))
@scen
def close_only_twice():
    a = mk('cot'); o = late('cot'); yield; return dict(a_close=E(os.close, a), o_close=E(os.close, o), late=fs(late('cot')))
@scen
def cp_again():
    a = mk('cpa'); yield; c = E(os.close, a); r = os.spawnlp(os.P_WAIT,'sh','sh','-c',f"exec cp {p('synced_src')} {p('cpa')}"); b = late('cpa', R)
    return dict(close=c, cp=r, read=rd(b), fsync=fs(b))
open(p('synced_src'), 'wb').write(OLD)
import time
cr = subprocess.Popen(['bash','-c','read x; '+LOSE+' >/dev/null; echo $?'],stdin=subprocess.PIPE,stdout=subprocess.PIPE,text=True)
if 'e4' not in D: warm = subprocess.Popen(['python3','/home/user/lab/warm.py',D]); time.sleep(4)
for k in ('fork_exit','cp_again'): S[k]=S.pop(k)
g = {n: f() for n, f in S.items() if not only or n in only}
for n in g: next(g[n])
if 'e4' not in D: warm.kill()
cr.stdin.write('go\n'); cr.stdin.flush()
if cr.stdout.readline().strip()!='0': sys.exit('the loss command failed')
for n in g:
    try: next(g[n]); v = {}
    except StopIteration as e: v = e.value
    except OSError as e: v = {'!': str(e)}
    print(f'{n:20}', ' '.join(f'{k}={x}' for k, x in v.items()), flush=True)
