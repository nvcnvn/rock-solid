# Room on a link

The network driver ends a connection with 32 MiB queued and loses what was on it ([Runtime in Go](modularity.md#runtime-in-go)). A sender that keeps more than that unanswered and sends it all again after a break would fill each new connection and lose it, for ever, with every machine well. So three senders hold back what is due while 12 MiB of theirs (`LinkRoom`) are on their way over one link, and send it in order as room comes:

- **A chunk client's writes** to one storage loop. Writes held back count as unanswered, so the oldest one named stays right. After a break [one goes until it arrived](tcp-driver.md#clients-writes-wait-in-a-line).
- **A chunk client's reads,** by the bytes they ask for, since the answers fill the link back.
- **A primary's copies to one member,** recovery's images among them: 24 MiB of clients' writes and four images of 4 MiB can be unacknowledged at once.

A write or copy that has left the link holds no room, answered or not. A connection keeps order, so the answer to one send shows that all before it arrived. Where writes wait at the node, as those of a stopped PG do, no answer comes; so a client with writes held back sends a *probe* behind them, a read of no pool, which any replica refuses at once, and a primary takes the answers to its lease requests the same way. One PG's stopped writes then never hold up another's, and the bound costs no throughput while a link's bandwidth times its round trip stays under 12 MiB (100 Gbit/s at 1 ms).

The same rule frees a copy's buffer. A member may never answer one: its node restarted and dropped the copy before its replica ran, or its disk hangs, and the PG's next interval goes on without it while the link holds. A buffer kept until an answer or a lost link would be kept for good, and a few of 4 MiB leave a storage loop no room for any client's write. So once a version has ended, an answer to anything sent to the member after its copy frees it, and a primary that still keeps one asks each such member once a second with a lease request at epoch 0, which is refused at once. Rejected: a member that refuses what comes before its replica runs, which leaves the hung disk; and freeing at the version's end, while the copy may still be on its way.

A block asked of a member, for a merge or a repair, waits likewise, so it is asked for again, from the first member, once its PG has a new interval.

A read holds room until its answer or refusal, since an answer that came later would find the link full. A read that waits at its primary for an older write of its chunk therefore waits 50 ms at most: a member that answers nothing would otherwise have such reads hold up those of every healthy PG of the node for as long as it is silent. Reads that meet a slower write come back at the client's next try, up to twice as late as it.

The other 8 MiB and more are for what else a link carries: what a fenced session's client left there beside the next one's, the images a member asks for as a primary (four at a time), peering's pages (1 MiB), Raft's appends (3 MiB a group), leases and metadata. Several of these at their most can still fill a link and close it once; what is sent again after that is under the bounds. An image is 4 MiB but for a chunk with very many resend records, up to 16 MiB, so four can pass a link by themselves: once a link broke with several asked of a member, the primary asks it for one at a time until one came.

Rejected: a bound on unanswered bytes, which a stopped PG's writes would use up for as long as it is stopped; a larger queue in the driver, which moves the limit and takes the memory of every slow peer; a driver that refuses a send and keeps the connection, as each machine above it would need a path for a send that did not go.
