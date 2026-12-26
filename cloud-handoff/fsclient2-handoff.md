# fsclient, second author: handoff
Worktree $S/fsclient, branch wip/fsclient. On b78184fc4: 53185ad1c (item 2), af2af56a3 (item 3, Fixes #550), 099e22b59 (item 4). Item 5 is in the tree, being checked.

## Step 0: seeds 8799, 9014, 11314. The test's fault; no synced data is lost. A narrower real fault was found beside it, as on main.
- The review's test as it stands passes at the three seeds (run): the late copies change its random stream. The first author's logs of the three are
  in $S/ord-bad.txt and ord-good.txt.
- With late copies added again, 4 of 16,000 orders fail (482, 1582, 5956, 9700; run). All have one shape: size 0, "oldoldold" written and not
  synced, the daemon dies, an O_TRUNC open finds size 0, and the other node's raw Extend covers those bytes.
- Script (run): with the raw Extend the bytes show; with a real node's truncate up in its place they read as zeros, as it looks at the gap and
  settles the file. The same 16,000 orders with the raw Extend skipped where a real node would settle: 0 fail (run).
- **Real, narrower, not fixed:** node B looks at the gap and finds it empty, and its extension is on its way. Node A writes there, not synced; A's
  daemon dies; its successor's truncate to 0 or O_TRUNC finds size 0 and changes nothing, and returns 0. B's extension lands: the old bytes show.
  Run here and on be0e73cf8 (origin/main), the same on both. What shows is unsynced bytes of the same file after a truncate; nothing synced is lost.
- Why not fixed: having a truncate to the size the file has cut what lies past it, as TruncateDown of models/purge does, was tried. It closes the
  truncate, not O_TRUNC. It puts a purge on every truncate of a file to its own size (counted: 4 ops and a purge for 2 ops), which later appends wait
  for, and it cuts other live nodes' unsynced writes. That is a decision, not a small fix. It needs an issue.
- Scratch tests: $S/fsc2-z/zz_*_test.go (copy into internal/fsclient; TestZZSeedShape, TestZZLookThenDeath). The patch tried: $S/samesize.patch.
