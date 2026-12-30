#!/usr/bin/env python3
"""posix-tools.py A B SCRATCH: everyday tools and calls whose file times, sizes and bytes must hold on one volume,
and what they say of POSIX ACLs, which a volume refuses.

A and B are two mounts of it, one directory of a local file system for the control run; SCRATCH is a local directory
that is there. It prints "said <case>" with a tool's words, "pass <case>" or "fail <case> <why>" a check and
"done <checks>" at the end: a tool that is missing or fails ends it before that line, with the error.
"""
import fcntl
import os
import subprocess
import sys

a, b, scratch = sys.argv[1:]
OLD = 1_000_000_000 * 10**9 + 123456789
SECOND = OLD // 10**9 * 10**9
checks = 0
volume = a != b


def check(name, got, want):
    global checks
    checks += 1
    print(f"pass {name}" if got == want else f"fail {name} got {got}, want {want}", flush=True)


def run(*cmd):
    subprocess.run(cmd, check=True)


def write(path, data):
    with open(path, "wb") as f:
        f.write(data)


def keeps(name, path, want=OLD):
    check(name, os.stat(f"{a}/{path}").st_mtime_ns, want)
    check(f"{name}:other-mount", os.stat(f"{b}/{path}").st_mtime_ns, want)


os.mkdir(f"{scratch}/d")
for n in ("one", "two"):
    write(f"{scratch}/d/{n}", os.urandom(300000))
    os.utime(f"{scratch}/d/{n}", ns=(OLD, OLD))
src = f"{scratch}/d/one"
run("tar", "-C", scratch, "-cf", f"{scratch}/t.tar", "d")
os.mkdir(f"{a}/tar")

# Tools that write a file and set its times, before its close (cp, tar) or after (rsync, install).
run("cp", "-p", src, f"{a}/cp")
keeps("cp-p", "cp")
run("cp", "-p", f"{a}/cp", f"{a}/cp2")
keeps("cp-p-within", "cp2")
run("cp", "-p", "--sparse=always", src, f"{a}/cp3")
keeps("cp-p-sparse", "cp3")
run("cp", "-a", f"{scratch}/d", f"{a}/cpa")
keeps("cp-a", "cpa/two")
run("install", "-p", src, f"{a}/inst")
keeps("install-p", "inst")
run("rsync", "-a", f"{scratch}/d/", f"{a}/rs/")
keeps("rsync-a", "rs/two")
run("rsync", "-a", "--inplace", f"{scratch}/d/", f"{a}/rsi/")
keeps("rsync-a-inplace", "rsi/two")
run("tar", "-C", f"{a}/tar", "-xf", f"{scratch}/t.tar")
keeps("tar-x", "tar/d/two", SECOND)
run("bash", "-c", f'exec 3>"{a}/sh"; echo hi >&3; touch -d @1000000000 "{a}/sh"; exec 3>&-')
keeps("touch-d-open", "sh", SECOND)

fd = os.open(f"{a}/w", os.O_CREAT | os.O_RDWR, 0o644)
os.write(fd, b"x" * 100)
os.utime(fd, ns=(OLD, OLD))
os.fsync(fd)
check("futimens-fsync", os.stat(f"{a}/w").st_mtime_ns, OLD)
os.write(fd, b"y" * 100)
os.close(fd)
check("write-after-futimens", os.stat(f"{a}/w").st_mtime_ns > OLD, True)

# A truncate to the size its node last read, once the other mount appended.
fd = os.open(f"{a}/tr", os.O_CREAT | os.O_RDWR, 0o644)
os.write(fd, b"a" * 64)
os.fsync(fd)
with open(f"{b}/tr", "ab") as f:
    f.write(b"b" * 64)
os.ftruncate(fd, 64)
check("ftruncate-held-size", os.stat(f"{b}/tr").st_size, 64)
os.close(fd)

# A page one mount cached, once the other changed it and set the mtime back.
write(f"{a}/in", b"A" * 8192)
os.utime(f"{a}/in", ns=(OLD, OLD))
write(f"{scratch}/new", b"B" * 8192)
os.utime(f"{scratch}/new", ns=(OLD, OLD))
fd = os.open(f"{b}/in", os.O_RDWR)
os.pread(fd, 8192, 0)
run("rsync", "-t", "-I", "--inplace", f"{scratch}/new", f"{a}/in")
keeps("rsync-t-inplace", "in")
fcntl.lockf(fd, fcntl.LOCK_SH)
check("locked-read-after-mtime-set-back", os.pread(fd, 1, 0), b"B")
with open(f"{b}/in", "rb") as f:
    check("open-after-mtime-set-back", f.read(1), b"B")
os.close(fd)
# Access times: set by hand they hold, and on a volume a read does not move them, as each would cost a metadata write.
write(f"{a}/at", b"z" * 100)
os.utime(f"{a}/at", ns=(OLD, OLD))
run("touch", "-a", "-d", "@1100000000", f"{a}/at")
for m in (a, b):
    st = os.stat(f"{m}/at")
    check(f"touch-a-d:{'here' if m == a else 'other-mount'}", (st.st_atime_ns, st.st_mtime_ns), (1_100_000_000 * 10**9, OLD))
if volume:
    with open(f"{a}/at", "rb") as f:
        f.read()
    check("read-leaves-atime", os.stat(f"{a}/at").st_atime_ns, 1_100_000_000 * 10**9)
run("touch", "-a", f"{a}/at")
st = os.stat(f"{a}/at")
check("touch-a", (st.st_atime_ns > 1_700_000_000 * 10**9, st.st_mtime_ns), (True, OLD))


# POSIX ACLs: a volume refuses them in words, never silently, and nobody's access changes; the local directory takes them.
def says(*cmd):
    p = subprocess.run(cmd, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True, env={**os.environ, "LC_ALL": "C"})
    return p.returncode, p.stdout


def refused(name, *cmd, fails=True):
    rc, out = says(*cmd)
    check(name, (rc != 0, "Operation not supported" in out), (volume and fails, volume))
    if volume:
        print(f"said {name} exit {rc}: {out.strip()}", flush=True)


def reads(uid, gid, mount, path):
    # From inside the mount: the user may not enter the directories above it.
    cmd = ["setpriv", f"--reuid={uid}", f"--regid={gid}", "--clear-groups", "cat", path]
    return subprocess.run(cmd, cwd=mount, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL).returncode == 0


STRANGER, GROUP = 54321, 54322
os.chmod(scratch, 0o755)
os.mkdir(f"{a}/acl")
os.chmod(f"{a}/acl", 0o755)
os.mkdir(f"{a}/acl/dir")
write(f"{a}/acl/f", b"open to all")
os.chmod(f"{a}/acl/f", 0o644)
check("acl-before", reads(STRANGER, STRANGER, a, "acl/f"), True)
refused("setfacl-close", "setfacl", "-m", f"u:{STRANGER}:---", f"{a}/acl/f")
check("setfacl-close:stranger-reads", reads(STRANGER, STRANGER, a, "acl/f"), volume)
check("setfacl-close:mode", os.stat(f"{a}/acl/f").st_mode & 0o7777, 0o644)
refused("setfacl-default", "setfacl", "-d", "-m", f"u:{STRANGER}:rwx", f"{a}/acl/dir")
if volume:
    # There is no ACL to remove, and so nothing to refuse.
    check("setfacl-remove", (says("setfacl", "-k", f"{a}/acl/dir"), says("setfacl", "-b", f"{a}/acl/f")), ((0, ""), (0, "")))
    check("listxattr", os.listxattr(f"{a}/acl/f") + os.listxattr(f"{a}/acl/dir"), [])
    check("getfacl", says("getfacl", "-cp", f"{a}/acl/f"), (0, "user::rw-\ngroup::r--\nother::r--\n\n"))
    rc, out = says("ls", "-l", f"{a}/acl/f")
    check("ls-l", (rc, out.split(" ")[0]), (0, "-rw-r--r--"))

# Copies of a file with an ACL, and of one without, whose modes the tools set by an ACL call or chmod.
write(f"{scratch}/plain", b"p" * 1000)
os.chmod(f"{scratch}/plain", 0o640)
os.mkdir(f"{scratch}/aclsrc")
write(f"{scratch}/aclsrc/f", b"q" * 1000)
os.chmod(f"{scratch}/aclsrc/f", 0o600)
run("setfacl", "-m", f"u:{STRANGER}:r--", f"{scratch}/aclsrc/f")
run("tar", "--acls", "-C", scratch, "-cf", f"{scratch}/acl.tar", "aclsrc")
run("tar", "--acls", "-C", scratch, "-cf", f"{scratch}/plain.tar", "plain")
os.mkdir(f"{a}/acl/untar")
for name, cmd in {
    "cp-p": ["cp", "-p", f"{scratch}/plain", f"{a}/acl/cp-p"],
    "cp-a": ["cp", "-a", f"{scratch}/plain", f"{a}/acl/cp-a"],
    "rsync-A": ["rsync", "-aA", f"{scratch}/plain", f"{a}/acl/rsync-A"],
    "install": ["install", "-m", "640", f"{scratch}/plain", f"{a}/acl/install"],
    "tar-acls": ["tar", "--acls", "-C", f"{a}/acl/untar", "-xf", f"{scratch}/plain.tar"],
}.items():
    path = f"{a}/acl/untar/plain" if name == "tar-acls" else f"{a}/acl/{name}"
    rc, out = says(*cmd)
    if name == "tar-acls" and volume:
        # tar sets each file's ACL, one that is only its mode too, and warns when it can't.
        check("tar-acls:warns", "Operation not supported" in out, True)
        out = ""
    check(f"{name}:no-acl", (rc, out, oct(os.stat(path).st_mode & 0o7777), os.stat(path).st_size), (0, "", "0o640", 1000))
if volume:
    rc, out = says("cp", "-p", f"{a}/acl/cp-p", f"{scratch}/back")
    check("cp-p-from-volume", (rc, out), (0, ""))
refused("cp-p-acl", "cp", "-p", f"{scratch}/aclsrc/f", f"{a}/acl/cp-p2")
refused("cp-a-acl", "cp", "-a", f"{scratch}/aclsrc", f"{a}/acl/cp-a2")
refused("rsync-A-acl", "rsync", "-aA", f"{scratch}/aclsrc/", f"{a}/acl/rsync-A2/")
refused("tar-acls-acl", "tar", "--acls", "-C", f"{a}/acl/untar", "-xf", f"{scratch}/acl.tar", fails=False)
for path in ("cp-p2", "cp-a2/f", "rsync-A2/f", "untar/aclsrc/f"):
    # The mode's group bits are the ACL's mask, so without the ACL the file's group gets what its named users had.
    check(f"{path}:group-reads", reads(STRANGER + 5, 0, a, f"acl/{path}"), volume)
    check(f"{path}:stranger-reads", reads(STRANGER, STRANGER, a, f"acl/{path}"), not volume)

# What a pod's fsGroup does: the group and its bits on everything, no ACL.
for path in ("dir", "f"):
    os.chown(f"{a}/acl/{path}", -1, GROUP)
    st = os.stat(f"{a}/acl/{path}")
    os.chmod(f"{a}/acl/{path}", st.st_mode & 0o7777 | (0o2770 if path == "dir" else 0o660))
os.chmod(f"{a}/acl/f", 0o660)
if volume:
    check("fsgroup", (reads(STRANGER, GROUP, b, "acl/f"), reads(STRANGER, STRANGER, b, "acl/f")), (True, False))
print("done", checks)
