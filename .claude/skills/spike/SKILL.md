---
name: spike
description: Run a throwaway experiment that answers one design question against real kernels, libraries or hardware (FUSE, SPDK, RDMA, Samba, io_uring, eBPF...) before the design commits to it. Use when the user asks to spike, prototype, measure or check whether something works, or when a design open question can only be settled by measurement. Covers layout under spikes/, building without root, recording results and feeding conclusions back into docs/design/.
---

# Spike

A spike answers **one question** that shapes the design. Its findings last, not its code. Examples: [fuse-coherence](../../../spikes/fuse-coherence/), [bypass-drivers](../../../spikes/bypass-drivers/).

## 1. Agree with the user first

- **Question:** one sentence that ends in "?" and names the decision it unblocks.
- **Tests:** numbered (T1, T2; S1...), each with its expected outcome written down *before* it runs. Some try to break the hypothesis.
- **Stand-ins:** what replaces the real system (two mounts for two nodes, Soft-RoCE for a NIC), and which conclusions each can't support.

## 2. Build

```
spikes/<name>/
  README.md       Question, Setup, run commands, results tables, Conclusions
  fetch.sh        shallow clones at pinned tags, a user-local sysroot from .debs
  env.sh build.sh paths into vendor/; builds into bin/
  *.c, run.py     the harness
  results*.txt    raw output, first line: kernel, library versions, date
  setup-root.sh   only if root is unavoidable, with teardown-root.sh
  .gitignore      vendor/ bin/ work/
```

- **No root, no `apt install`:** `apt-get download` and `dpkg -x` into `vendor/sysroot` (as `bypass-drivers/fetch.sh`). If root is truly needed, put it in `setup-root.sh` and **ask the user to run it**;
  never run sudo yourself.
- C against the C library, without bindings; Go (own `go.mod`) when the question is about Go.
- Each check prints `[OK ]`, `[STALE]` or `[FAIL]` with `got=`, `want=` and µs. On every exit, stop processes and unmount (`fusermount3 -u`).

## 3. Run

- Full output to `results*.txt`, never edited by hand: run again instead.
- A surprising result counts only once its cause is found in the source, cited by file and line at the exact tag.
- Cost too: latency p50 and **CPU per operation**, busy-poll and event modes apart.

## 4. Write up

The README: **Question**, one paragraph; **Setup** with versions, stand-ins and the commands to reproduce; **Results**, `| Test | Result |`, a row a test, the one that changes the design in bold; **Conclusions**,
numbered rules for the design, each with its measurement and what a stand-in limits.

Then, with the `design-doc` skill: its row in [spikes.md](../../../docs/design/spikes.md) (`<a id="appendix-<name>-spike"></a>`, the README, the sections it shaped, what it decided), each conclusion in the
section that owns it, the open questions it answers or raises, and a settled choice in "Alternatives considered". Spike and design change are one commit: `Add <name> spike`.
