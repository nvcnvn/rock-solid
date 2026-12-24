**A finding more, and it comes FIRST: #509's rule can hide the end of a program's own answered write.** Found by keepfix12 (its CLOUD-REPORT.md on cloud/keepfix12-c, "A bug beside this"):

    go test ./internal/fsclient -run '^TestAMountsHistoriesKeepTheirInvariantsWritingBack$' -seed 1149133001 -kept=true

at origin/cloud/keepfix12-c or origin/cloud/base-keep12-b. The file has 3,392 bytes committed, this node wrote [0, 4592), its flush succeeded, then `served` (internal/fsclient/io.go, of f0898beb2) read a purge entry still pending and ended the file at the committed size, so the READ at 4096 came back empty. Its author thinks (read, not proven) that `served` does not ask whether the node's write is newer than the truncate the entry is of, as the drain does by the `ctime`, so that a mount that keeps nothing can meet it too.
- Write that order as a scripted test on your base, without kept buffers: a truncate with its purge pending, a write of this node after it past the size, flushed or not, and a read of its end.
- Fix it in f0898beb2, and in the spec if the spec allows the hidden read: models/purge should have a property that a node reads its own write that came after the cut (10eb4a3ae is the commit of the rule).
- If the order is impossible without `-kept`, say why, and what in the kept path makes it so.
- The seed above must pass with your fix on keepfix12-c.
