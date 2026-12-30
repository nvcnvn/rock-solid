#!/usr/bin/env python3
"""One transaction on lists kept in files, run on a node: txn.py '[["append", 3, 7], ["r", 5, null]]'

List k is the file /mnt/rs/lists/k, one number a line. The transaction takes flock on every file it names, in order, exclusive
where it appends; runs its operations; syncs what it wrote; prints them with what was read; and lets go of the locks.
The directory lists is made on the volume and nowhere else. Once a killed daemon's mount is taken off, /mnt/rs is a plain local
directory until the node mounts again; when this test kept its files in /mnt/rs itself, each node wrote lists of its own there, and Elle rightly called that wrong.
Exit 0: done. 3: failed before anything was written. 4: failed after, so it may have happened.
--no-locks leaves the locks out, which the checker must notice.
"""
import fcntl, json, os, sys

ops = json.loads(sys.argv[1])
writes = {k for f, k, _ in ops if f == "append"}
wrote = False
try:
    files = {}
    for k in sorted({k for _, k, _ in ops}):
        files[k] = os.open(f"/mnt/rs/lists/{k}", os.O_RDWR | os.O_CREAT | os.O_APPEND)
        if "--no-locks" not in sys.argv:
            fcntl.flock(files[k], fcntl.LOCK_EX if k in writes else fcntl.LOCK_SH)
    for op in ops:
        f, k, v = op
        if f == "append":
            wrote = True
            line = b"%d\n" % v
            if os.write(files[k], line) != len(line):
                raise OSError("short write")
        else:
            op[2] = [int(x) for x in os.pread(files[k], 1 << 20, 0).split()]
    for k in writes:
        os.fsync(files[k])
    print(json.dumps(ops))
except (OSError, ValueError) as e:
    print(e, file=sys.stderr)
    sys.exit(4 if wrote else 3)
