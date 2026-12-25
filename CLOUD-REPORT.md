RUNNING: seeds 1 and 2 are faults of the check, not of the product; both checks are the same on main. Seed 3 is being followed. No repair is pushed yet.

## 1. Seed 107393437702, "a purge never misses a chunk written before a crash": a fault of the check (run)
The history of inode 0x1c2, each step seen in a run with prints added:
1. Daemon 0 raises the allocation to 1 chunk, then writes chunk 0. The file is unlinked while handles are open on it.
2. A synced direct write past the end fails, and the kernel takes the call back itself: a SETATTR of the size to 0. Its Txn
   leaves the allocation at 0 chunks and a purge entry for chunk 0.
3. The purger zeroes chunk 0 and removes the entry. The inode is still there.
4. The last handle closes. The inode is freed with no allocation, so it leaves no second purge entry.

That is right: the chunk was purged at step 3. The check (`purged`, `noteFreed` in `internal/fsclient/runchecks_test.go`) remembers a purge entry
only of an inode that is already gone, so it finds neither an allocation nor an entry. It leaves out the truncate run for this reason, but
the kernel's own truncate after a failed direct write cuts files in the other runs too.

## 2. Seed 107393437710, "a write through a handle whose writes a crash lost returned errno 0": a fault of the check (run)
Client 13 writes 4,264 bytes synced through a direct handle, which the kernel sends as two WRITEs, 4,096 and 168 bytes.
1. The first is stored, committed and answered.
2. The daemon stops, and with it another process's buffered bytes of the same file are lost.
3. The successor takes the second WRITE again and fails it EIO with that loss, as it must.
4. The kernel drops the error of a WRITE that follows others in its call (`fuse_direct_io`), so the call returns 4,096.

`docs/design/lost-writes.md` describes this: that error counts as a close's does, and the handle's next sync fails too. The check (`lostCall`,
`internal/fsclient/runadopt_test.go`) takes any return of 0 for a loss passed over.

## 3. Seed 62970127
Not known yet.
