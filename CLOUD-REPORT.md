RUNNING: the fix of #501 is finished and pushed; the rest of the purge configurations, seeds and traces still run.

Branch: `cloud/emptysettle-d`, three commits on `origin/cloud/base-client10`, then this report. `cloud/emptysettle`, `-b` and `-c` are
earlier states of the same work (a generated schema, a comment of the spec, a lint finding in a test); drop them. No note was in the
mailbox (`notes/emptysettle.md`), looked for after each long step.

- models/purge: every purge entry names space to free
- meta, node, ops: status names a file whose purge entry cannot be read
- meta, fsclient: a file cut to nothing under a settle is not left with an entry nobody can read (`Fixes #501`)

## The cause, in plain words

1. A client wrote past the end of a file and died. Node A writes further on, looks at the bytes in between and finds the dead client's.
2. While A looks, node B cuts the file to nothing, and the purge of that cut runs. A reads the new attributes beside its look.
3. A now wants the found bytes zeroed and puts an entry on the list of space to free. No chunk is left, so the entry is "from chunk 0 to
   chunk 0", which `DecodePurge` refused.
4. Nothing took the entry away, and nothing told the operator.

## What a user sees while such an entry exists

Run with a script on the base and on this branch, but for the rows marked "read".

| Call | Before | After |
| --- | --- | --- |
| Truncate to a smaller or the same size, or `O_TRUNC` | `EIO`, every time | success at once |
| Truncate to a larger size | `EIO` | waits for the purger to take the entry, then success |
| Write past the end | never answered | the same |
| `fsync` or close after a longer write | never answered | the same |
| Read | right | right |
| Unlink | success, but the space is never freed (read: `freeTxn` gives up) | success, and the space is freed |
| Delete of the volume | works and frees all, as it removes the volume's keys by range (read) | the same |

The wait after the fix is that of any settle: the nodes that have the file open answer its drain first.

## What was decided

- **Where the fix is:** `FS.Settle` (internal/meta/settle.go) puts nothing and says so when no chunk lies past the size. Every settle goes through
  it. The call starts again from fresh attributes (`Machine.settle`, internal/fsclient/gap.go).
- **Entries already on a cluster:** a settle's entry that names no space is now read as what it says. The purger drains and removes it by its
  usual path, with no punch and the check that the entry is still the one it read. A truncate or an unlink no longer waits for that.
  The old model already had the purger do exactly this with such an entry, and its configurations passed.
- **Never removed:** anything else that does not decode, a truncate's entry that names no space included, as no version ever put one.
- **What the operator is told:** before, nothing: `BadPurges` was counted and read by nobody, and `explain group` said "no entry pending". Now
  the purger remembers the file. `status` shows `purge_stalled` after a minute, `explain group` at once, with the inode, the volume, how many
  files have such an entry, what waits for it and what to do (upgrade the node if it is older, else a support bundle and an issue).
  The facts JSON has a new optional field, `purge.unread`.
- During a rolling upgrade a node of the old version still answers `EIO` until a leader of the new version has removed the entry.

## The model

The spec had the step and allowed the empty entry: `Settle` put one with no chunks, and the purger removed it. So TLC saw nothing wrong; only the code
could not read it. The spec now puts none (`SettlesSpace`, checked by `EntriesNameSpace`). `neg-settle-empty` takes the rule away and fails.

**One property of the base was too strict.** `ci-settle-empty` failed `OwnGapReadsZeros` with no settle in the trace, and the base's spec fails the
same configuration. A node took the attributes of a cut whose purge was pending, and the property blamed it for bytes that `Served`, the
rule of #509, already keeps out of its reads. It now looks only at bytes a read returns. The negatives that expect it still fail.

## Every place that writes a purge entry

`TestEveryPurgeEntryPutCanBeRead` runs raises, truncates, settles, partial purges and unlinks in random order (5,000 files) and reads back each entry.

| Writer | Can it put an entry its decoder refuses? |
| --- | --- |
| Settle | yes, this bug: at size 0, at a chunk's end, and where the rest of the allocation is its hole |
| Truncate, unlink, orphan's free, merge (`FS.purge`) | no: it puts nothing when the union is empty (test) |
| The purger's progress (`purgeTxn`) | no: it is written only with a punch left (test of `From`) |
| `metadata free` of lost files (`FreeLostFile`) | no: each file has a listed chunk (read) |
| Discard of a block volume | writes no purge entry (read) |

## Checks, on 00b4389c

First fresh seed, drawn: 781325248. Wall clock on 4 CPUs shared by all of it, so the times are long.

Still running; the table comes with the last state.

## Not fixed, found on the way

- **The base fails lint:** `internal/chunkstore/pool_room_test.go:61` is not gofmt-formatted on `cloud/base-client10`, and lint stops there. With that one
  file formatted, and nothing else changed, `scripts/lint.sh` passes in full on this branch. The base's owner needs to format it.
- `metadata disks` skips a purge entry it can't read without a word (cmd/rock-solid/metadisks.go:76), so it lists that file's chunks as named by nothing. Read only.
- The purger remembers at most 4,096 left files, those with an entry it can't read among them, so `status` can count too few. As before for left ones.

## Where this meets other branches

- `cloud/cutback-c` is in the base already. The change of `OwnGapReadsZeros` is to the property that branch extended.
- `docs/tech-debts.md` has an entry for reading the old empty settle, with what must hold to remove it.

## Left

- Not run: `deep` configurations, real kernels (`posix`), a rolling upgrade with an old node beside a new one.
