#!/usr/bin/env python3
"""posix-tools.py A B SCRATCH: everyday tools and calls whose file times, sizes and bytes must hold on one volume.

A and B are two mounts of it, one directory of a local file system for the control run; SCRATCH is a local directory
that is there. It prints "pass <case>" or "fail <case> <why>" a check and "done <checks>" at the end: a tool that is
missing or fails ends it before that line, with the error.
"""
import fcntl
import os
import subprocess
import sys

a, b, scratch = sys.argv[1:]
OLD = 1_000_000_000 * 10**9 + 123456789
SECOND = OLD // 10**9 * 10**9
checks = 0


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
print("done", checks)
