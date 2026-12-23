# Appends from several nodes

Programs on several nodes can append to one file (`O_APPEND`) while it is [write-shared](cache-modes.md): log writers, mostly. Each append lands whole at the file's end, none over another. A file one node has to itself needs none of this: its appends go to the daemon's buffer.

## Happy path

The file has an *append key*, a MetaStore key one session holds at a time. For each append the daemon:

1. takes the key in a `Txn` that also reads the file's size;
2. stores the bytes at that size, and ignores the offset the kernel sent, which comes from a size the kernel may hold stale;
3. in one `Txn`, raises the size to at least the end of the bytes and deletes the key;
4. answers the program.

## Promises

- **Two appends never share an offset** (`AppendsKept`).
- **A reader never sees an append's range before its bytes** (`NoAppendZeros`).
- **An appender that dies between its store and its commit leaves nothing visible.** Its bytes lie past the size, where the next append writes over them, until an extension other than an append covers them, as a lost flush's do ([Roadmap](roadmap.md#roadmap-and-open-questions)).

An append excludes other appends only: a positional write over the same bytes races it as any two writes do.

## Rules

- **Every append to a write-shared file takes the key, one under the file's lock too.** The lock keeps out only programs that take it. A locked append that stored at the size its node knew would land on the bytes of an unlocked one holding the key (`neg-append-no-key`).
- **The key is free once its session is gone with every fence acknowledged,** as a lock key is. It names the daemon that wrote it, and a successor settles append keys at adoption as it settles lock keys. A resent append reads its replay record before it takes the key.
- **A key another live session holds sends the append back** after `PurgePoll` (10 ms) plus a random wait, as a refused lock does.
- **A session never has two appends behind its key:** the kernel already serializes one node's appends to a file (`inode_lock` in `fuse_cache_write_iter`).

## An append beside a truncate

Each waits for the other, through the key and the file's purge entry (`AppendLive`):

- **A truncate commits only while the append key is absent;** one that finds it held is sent back as a refused take is. So no append is in flight on a live node when the size moves down, and none stores at an offset the truncate moved or has stored bytes it cut (`neg-truncate-no-key`, `neg-truncate-cuts-append`). A fenced appender's key is free, and the truncate cuts the bytes it stored past the new size as it cuts any others.
- **An append takes the key only while no purge of the file is pending,** since the purge would zero bytes stored after the truncate it runs for (`neg-append-over-purge`). Other extensions wait at their size commit.

[Step 4's window](old-handles.md#what-step-4-leaves-open) shows from its other side after a truncate: the kernel copies the append into the page its own size gives, which lies past the new end until the kernel takes an answer. A read on the node whose attribute answer the kernel dropped then still serves the page it held at the new end, from before the truncate.

## What it costs

- Two MetaStore round trips and the store per append.
- Contended, a refused take or truncate waits 10 to 20 ms with no queue, so one appender, or a truncate behind a stream of them, can starve.
- A crashed holder stalls every other appender and every truncate of the file until its fence, up to about 2 × `session_lease`.

## Rejected

- **Committing the size by compare-and-set before storing.** A reader on another node reads zeros where an append lands (a tailed log reads NULs and moves past them), they stay for good when the appender is fenced, and it fails the [linearizability check](testing-clusters.md#consistency-checks-real-clusters-and-ci) (`neg-append-size-first`).
- **Storing first and committing by compare-and-set after,** the loser writing again at the new size: the loser's first store can land after the winner's and overwrite bytes the winner was told it appended.
- **Reserving ranges apart from the size and committing the size in their order:** someone else must close a fenced appender's range.
- **A truncate that never waits,** each node's drain sending its append in flight back to store again at the size it read, still holding the key. The model passed it, but the restart is a second rule with three cases of its own (bytes stored before the node drained, an append at the new end, one past it), where the compare is one rule under one invariant. What the compare adds, a truncate waiting behind a crashed appender, every other appender already pays.

## Failure classes

| Failure | Mechanism | Property | Configurations (`models/recall`) |
| --- | --- | --- | --- |
| An appender fenced between store and commit, or appends racing | Append key; store before the size | `AppendsKept`, `NoAppendZeros` | `ci-append`, `ci-append-fence` |
| An append beside a truncate | The take waits for the purge; the truncate waits for the append key | `NeverDeletesNewer`, `AppendLive`, `AppendsKept` | `ci-drain-append`, `deep-drain-append` |

## Map

- **Spec:** `AppendTake`, `AppendStore` and `AppendCommit` in `models/recall/recall.tla`.
- **Code** (phase 7, **Appends from several nodes**): the key in `internal/meta`, the steps in `internal/fsclient`.
- **Settings:** `PurgePoll` (10 ms), `session_lease` (10 s).
