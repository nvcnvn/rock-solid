RUNNING: the cause of #540 is found and fixed (fsstress, not the mount); the checks run

- `symlink("")` is ENOENT from Linux itself; fsstress draws an empty target once in 4,096 symlinks. No mount bug.
- cloud/symlink540: 41b2b8246 patches the fsstress that posix.sh builds; the commit after it adds symlinks to the seeded runs and a scripted test.
