RUNNING: all three seeds are faults of the checks, not of the product, and main has all three checks as they are. Repairs with scripted tests follow.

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

## 3. Seed 62970127, EIO: a fault of the check (run), of the kind of #226
The failed call is a read, not a write (`Input[0]` is 514: kind 2, a read, of inode 2). A device answered it "unfound". PG 1.7, two copies:
1. Version 1.198 of chunk 0 is acknowledged on disks 3 and 4. 1.199 follows; disk 4 logs it, and disk 3's node crashes before it does. No client hears of 1.199.
2. Interval 4 keeps 1.198, as disk 3 proves 1.199 was never acknowledged, and lists disk 4, which has 1.199 over it, for a refill.
3. 145 ms after that decision disk 3's node crashes and its drive is wiped, before the refill. No disk can serve 1.198 by itself now.
4. Interval 8 reports the chunk unfound and its reads fail EIO until an operator's give-up, as `docs/design/epochs.md` says.

No acknowledged byte is lost: disk 4 holds them under 1.199, and the give-up keeps that copy. The check (`lostUnheard`, `internal/node/nodes_wb_proc_test.go`)
excuses such a read only if no write was acknowledged at the kept version and no disk holds a later one.
