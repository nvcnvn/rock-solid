# Kept buffers spike

**Question.** Can a mount's write-back buffers lie in memory another process holds too, with an entry per buffer written before each `write()` is answered, at no cost a writer sees, and does every byte stored before a `kill -9` survive it? It decides whether a daemon's crash has to lose acknowledged writes ([What a crash keeps](../../docs/design/kept-buffers.md#what-a-crash-keeps)).

**Setup.** One Go program, [main.go](main.go), with nothing but the standard library. It ran on Linux 6.18.44 in a Firecracker VM with 4 vCPUs (Intel Xeon at 2.1 GHz), Go 1.27.5, on 2026-12-23, the machine's other work stopped for the run, and again the same day on arm64: Linux 7.0.0-48-generic in a VM with 10 CPUs, Go 1.27.5. Raw output: [results.txt](results.txt), of the arm64 run the medians and counts.

- **C** times one write into a 32 MiB buffer area, the share a mount has today, filled from start to end from one frame of 128 KiB: median of 9 rounds of 100 ms per case, the cases in turn. An entry is two copies of 128 bytes; a write fills the older with eleven 8-byte fields and their CRC-32C, then stores its number atomically.
- **K** starts a writer of two threads. Each fills its own 128 KiB buffer in place with its write's number in every word, sets its entry, and answers through a pipe. The parent, which holds the memory as the holder would, kills it at a random time within 2 ms, waits for it, and compares the memory with the last answer.

```
./build.sh
./bin/kept > results.txt   # 20 s
```

x86 cores keep a program's stores in order for every observer and arm64 cores do not, so K has to pass on both. A VM guest's costs are not a storage node's: read the ratios.

[sizerule](sizerule/main.go) is a second program, for the rule that a file's size fails after a loss ([Lost writes](../../docs/design/lost-writes.md#what-size-the-file-shows)): on a real mount, Linux 6.18.44, it tries which calls ask the daemon for the size and with a handle or without. Its output is [sizerule/results.txt](sizerule/results.txt).

**Results,** on x86 but where a row names arm64.

| Test | Expected | Result |
| --- | --- | --- |
| C1, C2: the copy, in private and in shared memory | The same | 187 and 187 ns for 4 KiB, 6.1 and 6.1 µs for 128 KiB |
| C7: an entry alone | 20 to 30 ns | **23 ns** |
| C3: copy and entry | Copy and C7 | 190 ns for 4 KiB, 5.9 µs for 128 KiB: within the noise of the copy |
| C4: with a CRC-32C of the bytes too | 0.2 to 0.4 µs more, and 6 to 10 µs | 253 ns for 4 KiB (a third more), **12.1 µs for 128 KiB (twice)** |
| C5: copy, and the whole state of 100 open files rewritten | No figure set before | 676 ns for 4 KiB |
| C6: the bytes by `pwrite` instead of a mapping, and an entry | No figure set before | 505 ns for 4 KiB, 9.4 µs for 128 KiB |
| C0: the first touch of the area | No figure set before | 1.7 µs a page, 14 ms for the 32 MiB |
| K1: 1,500 kills over 507,937 answered writes | No answered write lost, no entry before its bytes | **None lost, none early**, though the kill cut 1,025 copies of the bytes and 17 of an entry |
| K2: the entry set before the bytes | Found | Found, in 377 of 1,000 buffers |
| arm64: C1, C3 and C4 for 4 KiB; for 128 KiB; C7 | The same ratios | 105, 125 and 528 ns; 1.7, 1.7 and **15.3 µs**; **12 ns**. A checksum of the bytes costs far more there |
| arm64: C0 | No figure set before | 5.1 ms for the 32 MiB |
| arm64: K1, 1,500 kills over 661,336 answered writes | No answered write lost, no entry before its bytes | **None lost, none early**, though the kill cut 810 copies of the bytes and 2 of an entry |
| arm64: K2 | Found | Found, 276 times in 500 kills |
| K1: a POSIX lock the writer took on the memory | Refused to the parent until the kill, free after | 1,500 of 1,500, both; on arm64 held at 1,500 of 1,500 |
| sizerule: `lseek(SEEK_END)`, `SEEK_DATA`, a cached read past the timeout | Ask with a handle | They do, and fail |
| sizerule: `stat`, `fstat`, `open` | Ask without | They do, get the older size, and the next `O_APPEND` write lands over the lost page |

**Conclusions.**

1. Buffers in a shared mapping cost what they cost today. An entry adds 23 ns on x86 and 12 ns on arm64, against 187 and 105 ns for the copy of 4 KiB and about 5 µs for the FUSE request around it.
2. A mapping keeps every byte stored before a `kill -9`, in the order they were stored, on x86 and on arm64.
3. The bytes get no checksum. It would double a 128 KiB write on x86 and make it nine times as long on arm64, and a kill in the middle of a copy in place, which a third of the buffers had here, would make it refuse bytes already answered (`keepbuf/neg-sum-over-data`).
4. An entry needs two copies: a kill does land inside one.
5. A POSIX lock on the memory tells a successor that its predecessor is gone, also through a descriptor that both share.
