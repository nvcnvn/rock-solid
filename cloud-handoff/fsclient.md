# Lane fsclient: what the reviews of #556 and #550 found
Read $S/brief-common.md. Worktree $S/fsclient, branch wip/fsclient: 05fb4e19f (a stack that waits to land on main) with the two commits of #556 and the twelve of #550 on it.
The reviews: `git show origin/cloud/review-attrjoin:CLOUD-REPORT.md` and `git show origin/cloud/review-cutanswer:CLOUD-REPORT.md`, read both whole. Their tests are on those branches, in internal/fsclient/.

1. **attrjoin finding 1, BLOCKING, and 2:** a mapped page written back through an O_DIRECT handle takes the handle's O_DIRECT mark away, and the kernel's truncate then cuts bytes that another node
   fsynced. The review tried: note the flag only of a WRITE without fuseproto.WriteCache. Finding 1 comes from the last commit of the lane ("a write refused for a lock left behind ..."), finding 2 is on main too.
   Check that a file opened without O_DIRECT, and one whose flag a program changes with fcntl, are still taken for what they are. docs/operator/concepts/guarantees.md if what can be lost changes.
2. **attrjoin finding 3:** a LINK sent again after a restart leaves a claim on the file's size that a commit ended.
3. **attrjoin finding 4:** scripts/conform.sh still lists recall-truncate-2-3 as an expected failure of #550, which passes now. Remove it, and see whether this lane then fixes all of #550; its text may be
   read with `gh api repos/nvcnvn/rock-solid/issues/550`.
4. **attrjoin finding 5:** the tests it wrote for rules that nothing held, and the one that holds nothing. Leave out its NITs.
5. **attrjoin finding 6:** the recall trace check takes a truncate that lands after its own node's commit, which the store refuses. models/recall/trace_recall.tla; a spec change passes its scripted traces, and seeds 0 to 19 of the recall runs.
6. **cutanswer findings 1 and 2:** a synced write lost when the first copy of a call that was built again lands late, and its record answers. The review tried `o.replayed && o.again` in `foreign`; look also at the
   raise of the allocation (io.go, near line 325), which it only read. Say what the wider rule costs an ordinary call that is sent again. docs/design/file-frontend.md near line 121.
Each is a commit of its own on top; do not rewrite the fourteen below. Items 1 and 6 lose data, so they come first.
