RUNNING: mount537 (#537)

/dev/fuse is there. Found so far:
- The first write fails with ENOSPC, on an empty pool, 1 ms after the pwrite. It is #508, reached without any voter dying: the lone control-plane
  voter's disk holds a round for over 1 s, so its leader ends its lease, and the next lease counts both mounts at 256 MiB each until it has heard them, past
  the 307 MiB write_limit of a 1 GiB disk. Reproduced by holding the disk to 400 kB/s: 4 of 4 runs. CPU load alone never shows it (24 of 24 pass).
- Takeover alone: 20 of 20 within 3.34 to 4.05 s of the pause. Beside load and on a slow disk: being measured.
