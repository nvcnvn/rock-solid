# Kept buffers spike

**Question.** Can a mount's write-back buffers lie in memory another process holds too, with an entry per buffer written before each `write()` is answered, at no cost a writer sees, and does every byte stored before a `kill -9` survive it? It decides whether a daemon's crash has to lose acknowledged writes ([What a crash keeps](../../docs/design/kept-buffers.md#what-a-crash-keeps)).

**Setup.** One Go program, [main.go](main.go), with nothing but the standard library. It ran on Linux 6.18.44 in a Firecracker VM with 4 vCPUs (Intel Xeon at 2.1 GHz), Go 1.27.5, on 2026-12-23, the machine's other work stopped for the run. Raw output: [results.txt](results.txt).

- **C** times one write into a 32 MiB buffer area, the share a mount has today, filled from start to end from one frame of 128 KiB: median of 9 rounds of 100 ms per case, the cases in turn. An entry is two copies of 128 bytes; a write fills the older with eleven 8-byte fields and their CRC-32C, then stores its number atomically.
- **K** starts a writer of two threads. Each fills its own 128 KiB buffer in place with its write's number in every word, sets its entry, and answers through a pipe. The parent, which holds the memory as the holder would, kills it at a random time within 2 ms, waits for it, and compares the memory with the last answer.

```
./build.sh
./bin/kept > results.txt   # 20 s
```

What the machine cannot tell: it is amd64, whose cores keep a program's stores in order for every observer. The argument for arm64 is in the design; run K there before the build relies on it. A VM guest's costs are not a storage node's either: read the ratios.

**Results.**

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
| K1: a POSIX lock the writer took on the memory | Refused to the parent until the kill, free after | 1,500 of 1,500, both |

**Conclusions.**

1. Buffers in a shared mapping cost what they cost today. An entry adds 23 ns, against 187 ns for the copy of 4 KiB and about 5 µs for the FUSE request around it.
2. A mapping keeps every byte stored before a `kill -9`, in the order they were stored.
3. The bytes get no checksum. It would double a 128 KiB write, and a kill in the middle of a copy in place, which a third of the buffers had here, would make it refuse bytes already answered (`keepbuf/neg-sum-over-data`).
4. An entry needs two copies: a kill does land inside one.
5. A POSIX lock on the memory tells a successor that its predecessor is gone, also through a descriptor that both share.
