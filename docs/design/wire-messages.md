# Wire messages

Client daemons, primaries, members and the control plane talk in messages the chunk store encodes by hand (`internal/chunkstore/wire.go`, [Runtime in Go](modularity.md#runtime-in-go)); each kind's fields are its type there, and `internal/chunkstore/testdata/wire_golden.txt` freezes the frames of every kind. A message is a [driver contract](modularity.md#modularity-sans-io-core-pluggable-drivers) `Msg`: a *frame* of at most 256 bytes inline, holding the version, the kind, the request ID and the kind's fields, and optionally one pool buffer holding the data, block i at byte i × 4096. MetaStore `Txn`s and reads use the same shape ([The router on the wire](metastore-sharding.md#metastore-sharding-and-hosts)).

## Happy path

**A client's write.**

1. The client daemon builds a frame naming the PG (the sender's table epoch, pool, PG and the PG's interval in that table), the chunk, the byte range, its session identity and a request ID, and puts the blocks the range touches in a pool buffer, the range's bytes at their offset.
2. The network driver sends frame and buffer with both lengths and a CRC32C over them.
3. The primary's driver reads the data straight into a fresh pool buffer, block-aligned; the decoder reads only the frame and the buffer's length.
4. The primary merges the edge blocks in place and sends each member the merged whole blocks under a request ID of its own.
5. Each reply names its request's ID; a reply to a request that carried data lets its sender free the buffer.

## Promises

- A corrupt or malformed message never panics and never applies: corruption ends the connection, a malformed frame is refused as an event.
- A reply never matches a request of another start of the requester at the same address, except by a draw of the same random base (2⁻²³ for a storage replica).
- Data lands block-aligned with no copy, and every buffer sent with a request is freed, since every request that carries data has a reply that can refuse it.
- No field a later phase needs takes a new wire version; after the first release, any change to a frame does.

## Failure classes

| Failure | What handles it | Checked by |
| --- | --- | --- |
| Bytes corrupted on the wire | CRC32C over frame and data; a mismatch ends the connection as a `PeerLost` | network driver tests |
| A truncated, overlong or inconsistent frame, a bad version, range, interval or status | Refused as malformed, an event | `chunkstore` decoder fuzz tests |
| A frame of another wire version | Refused as such | `chunkstore` wire tests |
| A late reply reaching a restarted requester at the same address | Request IDs from a random base per start | (no spec checks this yet: a probability, not a protocol rule) |
| A missing list for an older interval | Unanswered; the primary learns of the newer table from heartbeats | epoch model |

## The frame

Integers are little-endian, as in the [disk log](on-disk-format.md#on-disk-format), and a chunk ID is its 16 big-endian bytes. A reply names its request's ID. Every message about a PG carries its PG fields, the sender's table epoch and the PG's interval in that table ([Epoch changes](epochs.md#epoch-changes-and-failure-detection)); interval 0 does not exist. A version packs interval k over counter n, so 1.1 is `0x0000000100000001`, and 0 alone is the absent chunk. An optional version (`expect_ver`, `at_ver`) is a flag byte and 8 bytes, zero when absent; the flag byte also marks a client's flush under a [space grant](file-frontend.md#client-design).

- Every kind has one fixed layout except the three that carry lists (the heartbeat to the authority, the peering reply and the missing list), so the hot path sends only fixed-size frames. Longer frames, a report, peering reply or missing list with long lists, travel alone in a pool buffer, zero-padded to whole blocks; none is on the write path.

## Request IDs

A reply carries only its request's ID, and a peer sends it on whatever connection holds the requester's loop address when it answers. A restarted process has the same address, and a peer may answer late a request it parked for a table, read from its disk or committed, so an ID a peer echoes must differ from those of every earlier start at the address, not only within its own.

- A requester numbers its requests up from a base its start draws at random in the high bits: a storage replica (recovery reads, base fetches, member writes, peering, lease asks) in bits 32 to 54, which leaves 2⁵⁵ requests (over a thousand years at a million a second) below a member write's send count; a node's session heartbeats and fetches in bits 32 to 63; a client daemon's MetaStore client and chunk client in bits 32 to 62, below the bit a MetaStore server's own tokens set; a control-plane voter's lease asks from its start's seed.
- A machine replaced within a process numbers above the one before it, on the same address with no reconnect between: a later session's chunk client above the one it replaces, and the control-plane leader's failure detector, rebuilt each term and after an error answer, from its term in the high bits.
- Two starts drawing the same base, 2⁻²³ for a replica, is the gap left. A request answered at once could not reach a later start, since a restarted peer's hello replaces the connection it came in on, but such IDs follow the rule too, so that no match rests on when an answer is sent.

## Data is its own buffer

A write's blocks and a read reply's travel as the message's pool buffer, never inside the frame, and the receiving driver reads them straight into a fresh pool buffer: every block lands block-aligned with no copy. Rejected: padding the frame to a whole block ahead of its data, which would keep one buffer per message at 4 KiB of padding each; the driver contract already carries a frame and a buffer apart.

- Every request that carries data has a reply that can refuse it, so its sender always learns when to free the buffer, and a reply that carries a buffer is a `NetSend` marked `Reply`, freed once sent.
- The connection's own framing carries both lengths and a CRC32C over frame and data, as Ceph's msgr2 does in crc mode; a mismatch ends the connection as a `PeerLost` ([network driver](modularity.md#runtime-in-go)).

**Whole blocks on the wire.** A client's write carries the blocks its byte range touches, with the range's bytes at their offset in the first, which is the layout the [store](chunkstore.md#data-layer-chunkstore) takes, so the primary merges the edge blocks in place in the buffer it received. A sub-block write therefore costs a whole block on the wire (4 KiB instead of 512 bytes, 3.3 µs instead of 0.4 at 10 GbE). Rejected: sending only the range's bytes, which would give every driver a second, unaligned layout. A member's write carries the merged whole blocks, and a member's punch carries the at most two blocks its range covers in part, merged with zeros, so a member never reads a base. A range is at least a byte long and lies inside its chunk; a client answers a zero-length write itself.

## Fields for later phases travel from the start

So none of them takes a new wire version: each write and punch carries its volume's snapshot epoch ([snapshots](block-and-snapshots.md#snapshots-and-clones), phase 11), and the client's session ID and incarnation, request ID and oldest outstanding request ID for the [resend table](chunkstore.md#data-layer-chunkstore), and its session-table floor ([Sessions and fencing](sessions.md#sessions-and-fencing)), which a client's read carries too; a member's update carries the same identity. The phase 3 primary checks the incarnation ([Daemon restart and upgrade](file-frontend-ops.md#daemon-restart-and-upgrade)); the session ID is checked from phase 4 against the [session table](sessions.md#sessions-and-fencing). A purger's punch names its shard and the shard's Raft term ([Freeing space](freeing-space.md#freeing-space)); any other update carrying either is malformed.

**Leases and peering** carry what [Epoch changes](epochs.md#epoch-changes-and-failure-detection) needs and nothing more. A lease grant carries no table epoch, since the request reported the holder's; its support epoch, run ID and `CLOCK_MONOTONIC_RAW` reading ride every heartbeat of the loop pair too. A peering request carries only its PG fields; the reply gives the interval of the newest decision the member persisted for the PG (0 for none) and lists, for each chunk of the PG the member logged or lists, the versions [Which versions survive](epochs.md#epoch-changes-and-failure-detection) needs, names the run of its store, which the missing list sent back repeats ([Restarts](epochs.md#restarts)), and says whether the member's log is full, which keeps a member down for that alone a recovery source, and which chunks hold no block, whose copies [need no room](recovery-pace.md). A member acknowledges its missing list once durable, or refuses it, made from another run's reply or for another interval, with its own table epoch and interval; a request for an older interval goes unanswered, and the primary learns of the newer table from heartbeats.

## Errors are data

A frame of another version is refused as such; any other mismatch (a truncated or overlong frame, a data length other than the block count times 4,096, a bad version, range or interval, a status its reply kind does not take) is malformed. Neither panics: a bad message is an event. Only the sender's own mistake, such as a long frame given a data buffer, is a broken invariant. A read reply does not repeat its range, so the requester checks the data's length against its own read. After the first release a change to any frame takes a new version byte.

## Across releases

A rolling upgrade runs two releases side by side, so a message one encodes the other must read. On the node wire (the messages a storage node, a client daemon's session and the control-plane voters exchange with the control plane, `internal/meta/nodewire.go`, `voterwire.go` and `ctldelete.go`) the rule is:

- **A field is only ever appended**, at the end of its message's body; a field of a list's items goes in a list of its own at the end, in the items' order, as a report's halt causes do.
- **A decoder reads the fields it knows and ignores the bytes after them**, so an older node reads a newer leader's answer, and a field missing from an older sender's message reads as zero, which must mean what the older release meant. Where zero would be unsafe, as an empty list of volumes still pending reads as none pending, the reader relies on the field only from a sender whose release (a report's `Release`) or the format level has reached the release that sends it. Every field of the first release is required.
- **A field an older reader must not ignore is not sent until it can be read**: the sender writes it, or a new kind for it, only once the [format level](file-frontend-ops.md#daemon-restart-and-upgrade) reaches the release that reads it, as a stored kind is. An older node drops a kind it does not know.
- **Two bodies are canonical and stay exact**: the placement table and its delta, whose CRC a node compares with the leader's, so a node that skipped a field would fetch the table forever. A change to either, like one to a stored entry a message carries (a shard-map entry in the membership answer), is a stored-format change under the format level. Their decoders refuse trailing bytes.

The rule binds from the first release, whose body of every kind is frozen in `internal/meta/testdata/nodewire_golden.txt`, so a field changed in place rather than appended fails a test; until then any encoding changes in place and its golden file is regenerated. `v0.0.0-edge`, the build of `main` republished on every push, is not that first release and freezes nothing.

Rejected: a version per message, which needs either a receiver that decodes every older version (a decoder per release, kept forever) or a sender that knows each peer's release and encodes for it, and still needs the format level for a field that must not be ignored; a tag and length per field (protobuf), which lets a field be inserted anywhere for a byte or two per field on every report and heartbeat, where appending already covers every change and a list item's field costs one list; refusing trailing bytes and gating every new field by the format level, which leaves a newer leader's answer undecodable by an older node during the walk unless the leader encodes for the oldest node it heard, the same per-peer encoding.

The chunkstore frames, the MetaStore wire and the admin wire keep refusing a frame of another version or trailing bytes; their rule across releases is still open ([Rolling upgrade](../checklist/phase-6-restarts.md)). Under this rule a flag added to a frame with lists, such as a peering reply's, goes after its last list, read as false when absent.

## Map

- **Code.** `internal/chunkstore/wire.go` (every kind's encoder and decoder), `internal/chunkstore/testdata/wire_golden.txt` (the frozen frames), the network driver (connection framing and CRC32C).
- **Node wire.** `internal/meta/nodewire.go`, `voterwire.go`, `ctldelete.go`; `nodewire_compat_test.go` and `testdata/nodewire_golden.txt` hold each kind's sample and its first-release body.
- **Specs.** The fields leases and peering carry are those of [`models/epoch`](../../models/epoch/epoch.tla); the encoding itself has fuzz and golden tests, no model.
- **The version byte** is `WireVersion`, which is `core.ProtoChunk`, the protocol byte that tells a chunkstore frame from a group message on a shared connection ([The router on the wire](metastore-sharding.md#metastore-sharding-and-hosts)).
