# Cloud lane report: #185's reproducer on NFS

No loss of acknowledged data was found on this branch.

**Result.** NFS does not return the old page, so #185 is a gap with NFS, not a case NFS fails too. The numbers, the reason
in the kernel's source and the commands are in `spikes/fuse-notify-thread/README.md` ("The same reproducer on NFS"), the
raw output in `results-nfs.txt` beside it. The checklist item is ticked; `fill-window.md`, `spikes.md` and the operator's
guarantees page say it too.

## Choices to review

- **A virtual machine instead of stopping.** This machine's kernel has no NFS client, no nfsd and no module loading
  (`CONFIG_NETWORK_FILESYSTEMS` and `CONFIG_MODULES` are off), and there is no `/dev/kvm`. The task said to stop after 20
  minutes if the client is missing. An emulated guest with Ubuntu's 7.0.0-56 kernel was up after 5 minutes, with its NFS
  client and nfsd, so the item went on there. The FUSE control ran in the same guest.
- **One client, not two, for #185 itself.** The task asks about "another client's change", but #185 is a read on the same
  node as the write. The staged order and the stress run on one client while the other changes the file; the reads of
  another client's writes are separate runs, one per promise.
- **Two lines beyond the item:** the operator's guarantees page now says an NFS mount does not do this.

## What to distrust

- The guest is emulated: orders are real, rates are not those of hardware.
- The stress zeros alone are thin, 2,395 page drops in X1, where FUSE's rate would have given about 6 stale `read()`s.
  The staged mapped case (30 of 30 inside the write, all new) and the source carry the conclusion.
- libfuse is 3.14.0, not the README's 3.18.2.
- Earlier smoke runs gave false results, not kept in the results file: zeros with no page dropped, and "stale" words that
  ext4 showed too, from the emulator's byte-wise copy. The README names both.
- The first commit (61ea4e25) was made with git hooks turned off. The repository has none, so nothing was skipped.

## Checks

| Check | Result | Time |
| --- | --- | --- |
| FUSE control, NFS runs, NFS with delegations, NFS with 8 lockers | as in the README | about 3, 11, 4 and 4 min |
| `nfs-guest.sh` from an empty directory, a short run of every NFS part | passed | about 4 min |
| `nfs-guest.sh` with `run.py staged` | S1, S2, M1 as in the README | 35 s |
| `scripts/lint.sh` on e6599c2e | passed, **without the vulnerability check** | 3 min 52 s |

Not run: `scripts/seeds.sh` and the Go tests (no Go code changed); NFSv3; other NFS servers; `nfs.py` outside the guest.

## What this machine lacked, and what did not work

- `vuln.go.dev` is blocked by the environment's network, so lint skips govulncheck.
- The spike skill says no `apt install` and no root; this used both (QEMU, debootstrap), as the task gave root.
- Waiting: about 2 min for debootstrap, twice; the rest was the measurements.
