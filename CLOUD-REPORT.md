# Fixes for the review of #477 and #478

Branch `cloud/staleattr-2`: f8198e2e2 (#477), 1fe53f786 (#478), then this report. It replaces eaabfa904 and its parent; the base below them is the same (e61823b5d).

## Findings

| # | Fixed how | Test |
| --- | --- | --- |
| 1, words | `guarantees.md` names every call that can hide a close from one read, `ln` and `stat` as the rarer ones, which the kernel runs show too. `attribute-answers.md` says what stays open for a `SETATTR` of the size and for writes | the review's kernel tests |
| 1, code | A `SETATTR` of the size is answered before the later requests, in both orders they can share a fetch (`resizes`, 8 lines) | `TestASetattrOfTheSizeIsAnsweredBeforeTheLaterStats`, two truncate cases of `TestAReadSeesACloseThoughASetattrIsAnsweredAfterIt` |
| 2 | A CREATE of a file already there waits in a lapse as a LOOKUP does (`lapsed`). In #477's commit for the plain open, in #478's for one registered again | `TestACreateOfAFileAlreadyThereIsNotAnsweredInALapse`, `TestACreateRegisteredAgainIsNotAnsweredInALapse` |
| 3 | A CREATE registered again waits only for requests that want attributes; beside an unread LOOKUP it gives no timeout | `TestACreateRegisteredAgainIsAnsweredThoughReadsAndLookupsKeepComing` |
| 4 | A CREATE answered from its replay record follows the same rules as one registered again | `TestAResentCreateThatCutItsFileShowsAnotherNodesClose` |
| 5 | An entry whose second read failed gets no timeout | the failing-read cases of `TestAnAnswerWithAttributesIsReadAgainOnlyBesideALaterRequest` |
| 6 | Tests only | `TestAttributesReadAgainAreReadOnceMoreWhenALaterStatOvertakesThem` (two rules), `TestAttributesReadAgainBeforeALapseAreNoAnswerAfterIt`, `TestACreateRegisteredTwiceAgainShowsAnotherNodesClose` |
| 7 | The `Model:` line says it is a gap, not a proof. A new item in phase 7, "A call's own late answer in the recall model", owes the step and a negative configuration | none |

Each rule was undone alone in a copy of the tree, 14 in all: a test named above failed each time.

Two existing tests changed: the timeout assertion of finding 5, and the mount without a lease in `TestAHandleACreateGivesOnItsOpenersCredentialsIsListedBeforeItsReply`.
The five more the review's sketch needed do not change here, as a CREATE that makes a new file does not wait in a lapse.

`recall.tla` itself is not touched. The review suggested naming the gap in its list of steps; that comment would change the hash of every recall configuration and run them all again, so the phase 7 item asks for it.

## Finding 1 on the real kernel (6.18.44)

`TestReviewRealKernelReadBesideALateAnswer`, three runs each on an idle machine, reads of 200 that missed the close:

| Call | Grown file: eaabfa904 | Grown file: now | Same size: eaabfa904 | Same size: now |
| --- | --- | --- | --- | --- |
| chmod | 2, 0, 2 | 6, 2, 5 | 67, 81, 79 | 87, 69, 82 |
| utimes | 4, 3, 4 | 3, 0, 2 | 77, 80, 89 | 96, 69, 82 |
| link | 3, 1, 4 | 4, 5, 5 | 3, 2, 4 | 3, 1, 3 |
| truncate to its size | 134, 116, 128 | 65, 84, 81 | 200, 200, 200 | 200, 200, 200 |

The order helps the truncate and does not close it: the two threads still race. The code of chmod, utimes and link did not change in this respect; I read their differences as noise of three runs.

## Finding 2 on the real kernel

`TestReviewRealKernelReadInALapseBesideAnOpenThatCreates`, five runs each, reads of 300 that missed the close: 2, 1, 6, 5, 6 at eaabfa904, each at the old size; 0, 4, 5, 3, 4 now, each with the new size and an old first page.
So the daemon no longer gives the old size, but a read misses about as often: what is left is the race of two threads that take fresh answers together. Two plain stats show the same miss, in 0 to 9 of 300, at both commits.

A `pwrite` beside a read still hides the close in 50 of 50, and the next read is right each time (a check added to the review's test here).

## Checks

All on this machine, 4 CPUs, on the final code.

| Check | Result | Time |
| --- | --- | --- |
| all of `internal/fsclient`, `-count=1`, as 24 parts, 3 at a time | 735 pass, 0 fail, 4 skip themselves | 493 s |
| `internal/node`, `cmd/rock-solid`, `internal/frontend/fuse` | pass | 473, 294, 0.2 s |
| `CI=true scripts/fuse-review.sh kernel` | pass, none skipped | 384 s |
| `scripts/lint.sh`, `MODEL_GATE_BASE=ed52e3cbd` | pass; govulncheck skipped, its host is not reachable | 33 s |
| `scripts/pathcost.sh --check recall` | pass | 6 s |
| `SEEDS=300 scripts/seeds.sh`, all 21 seeded tests of `internal/fsclient` | pass | 4,069 s |
| the review's tests again, their helpers renamed to fit beside ours | all pass but `TestReviewRealKernelReadBesideALateAnswer`, which fails on any miss of a grown file; its numbers are above | 1 min |

The review's 1,500 random mixes ran with `REVIEW_LAPSED_CREATE=1`, which failed at eaabfa904 (seed 79).

Not run: TLC beyond the path cost, `scripts/conform.sh`, `scripts/fault-cost.sh`.

## Range-diff against eaabfa904

Without the two checklist files, whose lines are one long paragraph each.

```
1:  5c80d1d6 ! 1:  f8198e2e fsclient: a mount whose lease ran out holds its attribute answers, so a read misses no close
    @@ Commit message
         Now a LOOKUP or GETATTR whose fetch is answered in a lapse waits, as a READ's data does, and fetches
         again once the lease runs. It waits for no longer than the requests sent in the lapse do. The mount
         answers a drain meanwhile. After a fence the next session ends each: with the attributes of now, or with
    -    EIO for one through a handle of the fenced session.
    +    EIO for one through a handle of the fenced session. So does an open(2) with O_CREAT of a file already
    +    there, which the kernel sends as a CREATE when it holds the name as absent, as after another node's rename:
    +    its answer brings the file's attributes too, and it is held while its fetch or the question for its
    +    opener is out.
     
         The other replies that carry attributes:
     
           LOOKUP, GETATTR, STATX           held
    +      a CREATE that opens a file       held
    +        already there, no O_TRUNC
           READDIRPLUS                      harmless: node ID 0, so the kernel takes no attributes
           MKNOD, MKDIR, SYMLINK, a CREATE  harmless: a new inode, which no request sent before names
             that makes the file
           SETATTR, LINK, a CREATE that     not changed: the kernel takes their attributes unchecked, so they hide
    -        opens a file already there     another node's close with the lease running too (issue #478)
    +        truncates a file already there another node's close with the lease running too (issue #478)
     
         The recall spec already forbade the step: AttrReply needs the lease (Serving). No conformance trace
         could show it, as no trace line was an attribute answer. A mount now records one it gives with no lease
    @@ Commit message
         takes two.
     
         TestAReadAfterALapseSeesACloseThoughAnOlderFetchIsAnsweredInIt fails without the fix, for the LOOKUP and
    -    for the GETATTR, at 320b10be9 too.
    +    for the GETATTR, at 320b10be9 too. TestACreateOfAFileAlreadyThereIsNotAnsweredInALapse fails without the CREATE's
    +    hold, for the lapse during its fetch and during the question for its opener. One test's mount had no
    +    lease and gets one.
     
         Fixes #477
     
    @@ docs/design/sessions.md: What the rate bound costs: a client that dies, or canno
      **The client limits itself.** It sends no chunk write or metadata `Txn` after its lease ends, answers no `READ` with what its chunks returned after that instant, and gives the kernel no attribute or directory-entry timeout that reaches past it: each is the shorter of its 1 s and 77.4% of the lease left, less 25 ms. The lease ends on whichever of the node's two clocks shows it first ([Lease time](epochs.md#lease-time)), and its time left counts the raw clock's ticks as `CLOCK_BOOTTIME` ticks when that clock ends it; the kernel counts a timeout in jiffies, which run at `CLOCK_BOOTTIME`'s rate as the time daemon slews it, up to 22.6% slow, so a timeout of the whole time left would outlive the lease by up to 22.6% of itself. The cut costs nothing until the last 1.3 s of a lease, when the 1 s cache time is longer than what is left. Rejected: converting at the node's measured rate between its clocks, which the time daemon may change at any instant; and scaling the time left the holder reports, which every other user wants as the holder counts it (the mount's gate tests it for zero each pass, the facts show it and the audits read it), for the one consumer that hands it to a counter on one clock. The 25 ms covers the kernel rounding a timeout up to a whole jiffy and trusting it through that jiffy, up to two ticks, 20 ms at the lowest HZ. The kernel counts the timeout only once the requesting thread wakes after the reply (`fuse_do_getattr`, `fuse_do_statx`, `fuse_change_entry_timeout`), which scheduling delay or a CFS quota can put up to 100 ms late; the 1 s `ResumeThreshold` the holder takes off the lease absorbs that, as it absorbs a suspend too short to deliver `Resumed`. So a paused or cut-off client's kernel asks for a file's attributes again before it serves a cached page after the lease ends, and a changed `mtime` drops the page (`auto_inval_data`). The answer it takes then was read once the lease ran again: a fetch sent before, whose read may predate another node's close, is sent again, even when no pass of the node saw the lease at zero (the renewal and the fetch's answer can come in one pass). Mapped pages are the exception, since the kernel does not revalidate them (spike T5b).
      
     -**A lapsed daemon holds everything until it hears.** Past the lease's end the owners may treat the session as gone: once its fence is acknowledged they close its opens, end a [drain](freeing-space.md#freeing-space) it did not answer and free an unlinked file it still had open, so a size commit sent then could claim bytes a purge zeroed, and a read answered then could return them. So a daemon whose lease lapsed without word of a fence holds every request, every chunk write with its data copied, every `Txn`, and every `READ` whose chunks answered, until a renewal is answered; a control-plane failover shows as a pause, as in Chubby's grace period, and the held `READ`s then read again. If the renewal finds the session fenced, the held requests fail with `EIO` and none is sent under the new session. A `Txn` already sent is the shard's leader to refuse ([below](#a-late-txn)).
    -+**A lapsed daemon holds everything until it hears.** Past the lease's end the owners may treat the session as gone: once its fence is acknowledged they close its opens, end a [drain](freeing-space.md#freeing-space) it did not answer and free an unlinked file it still had open, so a size commit sent then could claim bytes a purge zeroed, and a read answered then could return them. So a daemon whose lease lapsed without word of a fence holds every request, every chunk write with its data copied, every `Txn`, every `READ` whose chunks answered, and every `LOOKUP` or `GETATTR` whose fetch did, until a renewal is answered; a control-plane failover shows as a pause, as in Chubby's grace period, and the held `READ`s and attributes are then read again. An attribute answer from before the lapse, written in it, would make the kernel drop the fresh one of a request sent since (`attr_version`), and a read would miss another node's close (issue #477). If the renewal finds the session fenced, the held requests fail with `EIO` and none is sent under the new session. A `Txn` already sent is the shard's leader to refuse ([below](#a-late-txn)).
    ++**A lapsed daemon holds everything until it hears.** Past the lease's end the owners may treat the session as gone: once its fence is acknowledged they close its opens, end a [drain](freeing-space.md#freeing-space) it did not answer and free an unlinked file it still had open, so a size commit sent then could claim bytes a purge zeroed, and a read answered then could return them. So a daemon whose lease lapsed without word of a fence holds every request, every chunk write with its data copied, every `Txn`, every `READ` whose chunks answered, and every `LOOKUP`, `GETATTR` or `CREATE` of a file already there whose fetch did, until a renewal is answered; a control-plane failover shows as a pause, as in Chubby's grace period, and the held `READ`s and attributes are then read again. An attribute answer from before the lapse, written in it, would make the kernel drop the fresh one of a request sent since (`attr_version`), and a read would miss another node's close (issue #477). If the renewal finds the session fenced, the held requests fail with `EIO` and none is sent under the new session. A `Txn` already sent is the shard's leader to refuse ([below](#a-late-txn)).
      
      **A resume drops the kernel's cache.** The kernel counts entry and attribute timeouts in jiffies (`fuse_time_to_jiffies`, `fs/fuse/dir.c`), which advance with `CLOCK_MONOTONIC` (`tick_do_update_jiffies64`) and so stop in a suspend: the resume adds the time slept to `CLOCK_BOOTTIME` alone (`__timekeeping_inject_sleeptime`). After a resume the kernel would trust what was left of each timeout, though the lease ran out. So on `Resumed` the node ends the session's lease first, and the daemon drops the kernel's attributes of every file it gave a handle of, a session's it has left too (`FUSE_NOTIFY_INVAL_INODE`, attributes only: [why](cache-coherence.md#cache-coherence-tiers)), so the next read fetches them and the kernel drops the pages they show changed. It spares a file whose attribute request it has in hand, having read the device dry first, since that request's answer refreshes them, but not one whose request a successor took resent: the predecessor may have given the file's attributes after the kernel sent it, and those would stay trusted. The drop makes the kernel discard the answer of every attribute request sent before it, so a `read()` or `lseek(SEEK_END)` waiting on a resent one would go on with the size and pages from before another node's close: such a revalidation (`FUSE_GETATTR_FH`) fails `EIO` instead, and so does its call (issue #188). A `stat()`'s is answered, as the kernel copies the answer to its caller whether it keeps it or not. The daemon notes the last failed one's unique with the file's handles in the state memfd, written before the drop, so a successor after a second crash fails it again ([Daemon restart and upgrade](file-frontend-ops.md#daemon-restart-and-upgrade)). Rejected: sparing the file and answering with a timeout of 0, which leaves whatever the predecessor gave since trusted past the lease, as the kernel discards the answer under those attributes too. It holds what the dry read took until a renewal is answered, as in a lapse. It drops nothing at a lapse without a resume, whose timeouts already ended: a drop raises the inode's `attr_version`, so the kernel would discard the answer to any attribute request it sent before and read on with its old size. A daemon may also die between the resume and its drop reaching the kernel, before or after the state it writes first (issue #296), and the kernel would trust the attributes under a successor that never saw the resume. So the state carries where the host's suspends had brought the clocks when the kernel last held no attributes from before one: `CLOCK_BOOTTIME` less `CLOCK_MONOTONIC`, which grows by exactly the time slept, and the VMClock disruption marker, which a restore with frozen clocks changes. A resume's drop moves it to the resume's clocks once written, and so does a suspend too short for `Resumed`, which owes none, so short ones never add up to a drop; the daemon writes the state again then. A successor that finds the host slept past it (by `ResumeThreshold`, as a loop counts a suspend) or the marker changed drops, with the same spare rule, every file it adopts, a fenced handle's too: a suspend past the lease fences the session, so the successor takes a new one, yet the kernel serves the pages all the same. Rejected for this crash: writing the drop before the state, which reopens the second-crash case above; a successor that drops every file it adopts, which would fail each resent revalidation at every restart; a mark per handle written with the drop, which misses a crash before the state; and `CLOCK_MONOTONIC_RAW` for the offset, which drifts from `CLOCK_BOOTTIME` by the oscillator's error, a second in hours, so a long-lived state would make every successor drop. What the drop leaves open is an [open question](roadmap.md#roadmap-and-open-questions).
      
     
    + ## internal/fsclient/adopt_test.go ##
    +@@ internal/fsclient/adopt_test.go: func TestAHandleACreateGivesOnItsOpenersCredentialsIsListedBeforeItsReply(t *tes
    + 		t.Fatalf("the CREATE asked for %d openers", len(h.openers))
    + 	}
    + 	g := NewMount(Config{Volume: vol, Pool: 1, Mount: 1, SlotLimit: 1 << 20}, 1)
    +-	g.m = h.m
    ++	g.m, g.until = h.m, h.ctx.Now+meta.SessionLease
    + 	out := &MountOutput{Openers: h.openers}
    + 	var listed []Handle
    + 	n := 0
    +
      ## internal/fsclient/attrs.go ##
     @@ internal/fsclient/attrs.go: func (m *Machine) stale(o *op, ino uint64) bool {
      // first: the riders sent after o answer here, before o, and the rest after o's reply. The kernel
    @@ internal/fsclient/attrs.go: func (m *Machine) stale(o *op, ino uint64) bool {
     +// mount holds the requests read since (Mount.Request), which stale does not see, and an answer
     +// from before the lapse would have the kernel drop theirs.
      func (m *Machine) current(o *op, out *Output) bool {
    -+	if m.left == 0 && !m.plant.lapsedAttrs {
    -+		m.parked = append(m.parked, o)
    ++	if m.lapsed(o) {
     +		return false
     +	}
      	ino, dir := attrWait(o)
      	m.share(o, ino, dir)
      	if !m.stale(o, ino) {
    +@@ internal/fsclient/attrs.go: func (m *Machine) current(o *op, out *Output) bool {
    + 	return false
    + }
    + 
    ++// lapsed parks o for Leased while the session lease is out, and reports whether it did.
    ++func (m *Machine) lapsed(o *op) bool {
    ++	if m.left > 0 || m.plant.lapsedAttrs {
    ++		return false
    ++	}
    ++	m.parked = append(m.parked, o)
    ++	return true
    ++}
    ++
    + // attrWait is the inode whose attributes o waits for to answer a LOOKUP or GETATTR, and whether
    + // as a directory, which reads its parent too; 0 for any other request or step.
    + func attrWait(o *op) (uint64, bool) {
     @@ internal/fsclient/attrs.go: func (m *Machine) lookup(o *op, out *Output) {
      		l.name = append(l.name[:0], o.req.Name...)
      		a := shown(n)
    @@ internal/fsclient/lapseattrs_test.go (new)
     +
     +import (
     +	"bytes"
    ++	"encoding/binary"
    ++	"fmt"
    ++	"slices"
     +	"testing"
     +
     +	"github.com/nvcnvn/rock-solid/internal/core"
    @@ internal/fsclient/lapseattrs_test.go (new)
     +		t.Errorf("%d requests still in hand", h.m.Pending())
     +	}
     +}
    ++
    ++// closedSize is the size of f once another node closed it (closes).
    ++const closedSize = 8192
    ++
    ++func (h *mount) answered(u uint64) bool {
    ++	return slices.ContainsFunc(h.replies, func(b []byte) bool { return binary.LittleEndian.Uint64(b[8:]) == u })
    ++}
    ++
    ++// closedFile is a mount whose root holds f, 4096 bytes, closed, and which answers only what the test does.
    ++func closedFile(t *testing.T) (*mount, uint64) {
    ++	h := newMount(t, Config{})
    ++	ino, fh := h.create(meta.RootInode, "f")
    ++	h.ok(h.write(ino, fh, 0, words(1, 0, 4096)))
    ++	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
    ++	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh}))
    ++	h.regs, h.held = nil, true
    ++	return h, ino
    ++}
    ++
    ++// closes stores another node's close of closedSize bytes.
    ++func (h *mount) closes(ino uint64) {
    ++	a := h.attr(ino)
    ++	a.Size, a.Mtime, a.Ctime = closedSize, a.Mtime+1e9, a.Ctime+1e9
    ++	h.setAttr(ino, a)
    ++}
    ++
    ++// answerNext answers the machine's oldest question to its opener, the store or the owner.
    ++func (h *mount) answerNext() {
    ++	h.t.Helper()
    ++	switch {
    ++	case len(h.openers) > 0:
    ++		tok := h.openers[0].Token
    ++		h.openers = h.openers[1:]
    ++		h.m.OpenerDone(&h.ctx, tok, &Creds{Override: true}, &h.out)
    ++	case len(h.sent) > 0:
    ++		s := h.sent[0]
    ++		h.sent = h.sent[1:]
    ++		h.answerTxn(s)
    ++	case len(h.reads) > 0:
    ++		rd := h.reads[0]
    ++		h.reads = h.reads[1:]
    ++		h.answerRead(rd)
    ++	default:
    ++		h.t.Fatal("the machine waits for no answer")
    ++	}
    ++	h.serve()
    ++}
    ++
    ++// openThere sends an open(2) with O_CREAT and flags of f, which the kernel holds as absent.
    ++func (h *mount) openThere(flags uint32) (fuseproto.Request, uint64) {
    ++	r := fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("f"), Mode: 0o100644, Flags: flags | 1}
    ++	return r, h.send(r)
    ++}
    ++
    ++// servedThen has the owner serve reads, then another node close f, then between run, before the machine
    ++// hears what was served.
    ++func (h *mount) servedThen(ino uint64, reads []Read, between func()) {
    ++	served := make([][]meta.KV, len(reads))
    ++	for i, rd := range reads {
    ++		served[i] = h.scanNow(rd)
    ++	}
    ++	h.closes(ino)
    ++	between()
    ++	for i, rd := range reads {
    ++		h.m.ReadDone(&h.ctx, rd.Token, served[i], &h.out)
    ++	}
    ++	h.serve()
    ++}
    ++
    ++// The same for a read called beside an open(2) with O_CREAT of f, which the kernel held as absent: the lapse
    ++// comes while its registration, which reads the attributes, or the question for its opener is out.
    ++func TestACreateOfAFileAlreadyThereIsNotAnsweredInALapse(t *testing.T) {
    ++	for _, asking := range []bool{false, true} {
    ++		t.Run(fmt.Sprintf("its opener asked for %v", asking), func(t *testing.T) {
    ++			h, ino := closedFile(t)
    ++			_, u := h.openThere(0)
    ++			for len(h.regs) == 0 && !slices.ContainsFunc(h.reads, func(rd Read) bool { return rd.Reg == meta.RegOpen }) {
    ++				h.answerNext()
    ++			}
    ++			for asking && len(h.openers) == 0 {
    ++				h.answerNext()
    ++			}
    ++			h.servedThen(ino, h.take(), func() { h.m.left = 0 })
    ++			if len(h.openers) > 0 {
    ++				h.answerNext()
    ++			}
    ++			if h.answered(u) {
    ++				t.Fatalf("answered in the lapse, with size %d after a close of %d", h.entry(u).Attr.Size, closedSize)
    ++			}
    ++			h.m.left = meta.SessionLease
    ++			h.m.Leased(&h.ctx, &h.out)
    ++			h.serve()
    ++			h.held = false
    ++			for len(h.openers) > 0 {
    ++				h.answerNext()
    ++			}
    ++			h.settle()
    ++			if e := h.entry(u); e.Attr.Size != closedSize {
    ++				t.Errorf("answered size %d once the lease ran again, after a close of %d", e.Attr.Size, closedSize)
    ++			}
    ++		})
    ++	}
    ++}
    +
    + ## internal/fsclient/ns.go ##
    +@@ internal/fsclient/ns.go: func (m *Machine) create(o *op, out *Output) {
    + 		m.opening(o, o.child, out)
    + 		o.step = createOpened
    + 	case createOpened:
    ++		if m.lapsed(o) {
    ++			return
    ++		}
    + 		if m.stale(o, o.child) {
    + 			m.opening(o, o.child, out)
    + 			return
     
      ## internal/fsclient/trace.go ##
     @@ internal/fsclient/trace.go: func (m *Machine) record(o *op, step trace.FileStep, ino, v, w uint64) {
2:  eaabfa90 ! 2:  1fe53f78 fsclient: a chmod's or link's late answer no longer hides another node's close from a read
    @@ Commit message
         session lease is out, the daemon reads them once more after its change
         landed and answers with those. That read goes out after the change was
         stored, so the mode or times the call set are in it. If it fails, the
    -    call still succeeds, as the change is stored. A LINK or a truncating
    -    CREATE beside a later LOOKUP that may name the file gives its attributes
    -    no timeout instead, so the kernel asks again. With no such request
    +    call still succeeds, as the change is stored. Then, or beside a later
    +    LOOKUP that may name the file, a LINK or a truncating CREATE gives its
    +    attributes no timeout, so the kernel asks again. With no such request
         nothing more is read. A stream of reads of the file cannot hold the
         answer back: only requests for attributes count, and they share a fetch.
    -    A CREATE that opens a file already there without truncating it had this
    -    check before.
     
    -    A truncating CREATE that must register its open again because the file's
    -    owner failed (issue #486) does so at this last step, also when the owner
    -    fails while the attributes are being read again, and answers with what
    -    that registration read.
    +    A SETATTR of the size (truncate, ftruncate, an open with O_TRUNC) is now
    +    answered before the later requests, not after them: until its answer the
    +    kernel throws away every other attribute answer, so a read whose answer
    +    came first went on at the old size. On Linux 6.18.44, a read beside a late
    +    truncate missed a close that grew the file in 116 to 134 of 200 tries
    +    before this order and in 65 to 84 after; the threads' own order decides
    +    the rest. chmod, utimes and link did not change: 0 to 6 of 200, where every
    +    one missed before this commit.
     
    -    Not closed: beside a chmod, chown or touch, one read can still miss
    -    another node's write that left the size as it was, because Linux drops
    -    the cached pages at that answer only for a new size. guarantees.md says
    -    so.
    +    A truncating CREATE that must register its open again, because the file's
    +    owner failed (issue #486) or the daemon restarted after the cut, does so
    +    at this last step, also when the owner fails while the attributes are
    +    being read again. It answers with what that registration read, by the
    +    same rules: not in a lapse, not beside a later stat it has not read
    +    after, but whatever READs of the file keep coming.
    +
    +    Not closed: any change of the file by a process on the reader's node, a
    +    plain write too, can hide another node's close from one read made at that
    +    moment; the next read is right. Beside a chmod that is mostly a close
    +    that left the size as it was, because Linux drops the cached pages at that
    +    answer only for a new size. guarantees.md names the calls.
     
         Tests: a read after the close with a SETATTR answered after it, the
         lease running and out, returned the old 4096 bytes before; chmod,
         utimes, link and create with O_TRUNC, each beside nothing, a stat, a
         stat with a failing read, and a LOOKUP; a chmod answered while three
         processes stat and reads keep coming. A CREATE registered again,
    -    the owner failing before or during the second read, shows the close. From the kernel's source only: the
    -    simulated kernel sends no LINK.
    +    the owner failing before or during the second read, shows the close. In
    +    landedattrs_test.go one test for each further rule; each fails with its
    +    rule undone: the second read is itself read again once a later stat or a
    +    lapse overtook it; the SETATTR of the size comes first; a CREATE registered
    +    again waits in a lapse, is answered under a stream of READs and LOOKUPs, and
    +    still shows the close when the owner fails twice or the daemon restarts.
    +    The simulated kernel sends no LINK; its case was run on the real one.
     
         The reasons for the rules on attribute answers move from
         cache-coherence.md, which passed 60 KiB, to a page of their own.
     
    -    Model: none, the specs' kernel has one attribute request per node and no answer taken unchecked, and the daemon sends no new kind of message.
    +    Model: none, and that is a gap, not a proof: CloseToOpen now rests on this new rule, but recall.tla cannot show it broken, as it has one attribute request per node and a node's own answer never touches the kernel's request. No rule it has is contradicted. The checklist item "A call's own late answer in the recall model" (phase 7) owes the step and its negative configuration.
     
         Fixes #478
     
    @@ docs/design/attribute-answers.md (new)
     +
     +**Requests share a fetch.** A file other processes keep using may have no round trip free of new requests, so a `LOOKUP` or `GETATTR` whose fetch went stale waits for another one's fetch of the same attributes sent after its own, when one is out, and answers with it. They wait for one fetch together and answer at the first that no request overtakes, where each fetching again on its own let the later ones answer while an earlier one waited without end (issue #148). A `READ` or `WRITE` overtakes a fetch too but fetches nothing to ride, so a stream of them still holds a `LOOKUP` or `GETATTR` back, an open item in [phase 6](../checklist/phase-6-testing.md).
     +
    -+**They answer latest-sent first.** The kernel drops an attribute answer sent before the inode's attributes last changed, which a write's completion and every answer it takes change, so an answer is dropped with every one sent before it (`attr_version`), and a `read()` whose answer it drops reads on from its cache; written first, the answer it takes drops the pages a new `mtime` shows changed before the others arrive. A reply only wakes its thread, which applies the attributes in its own context, so the order narrows that window rather than closing it ([What Tier 1 leaves open](fill-window.md#what-tier-1-leaves-open)).
    ++**They answer latest-sent first.** The kernel drops an attribute answer sent before the inode's attributes last changed, which a write's completion and every answer it takes change, so an answer is dropped with every one sent before it (`attr_version`), and a `read()` whose answer it drops reads on from its cache; written first, the answer it takes drops the pages a new `mtime` shows changed before the others arrive. A reply only wakes its thread, which applies the attributes in its own context, so the order narrows that window rather than closing it, beside a plain `stat` too ([What Tier 1 leaves open](fill-window.md#what-tier-1-leaves-open)). A `SETATTR` of the size is the exception and is answered before them all: from its request to its answer the kernel drops every other attribute answer (`FUSE_I_SIZE_UNSTABLE`), so a `read()` whose answer came first would go on at the old size.
     +
     +## Answers the kernel takes unchecked
     +
    @@ docs/design/attribute-answers.md (new)
     +
     +**A `SETATTR`'s `mtime` is 1 ns short.** The kernel takes that answer unchecked and drops pages only at a new size (`fuse_do_setattr`), so the stored `mtime` would hide another node's commit from the next holder's `GETATTR` (issue #184); short of it, the next fetch, made by every read and `stat`, drops the old pages; only a `statx` skipping the fetch (`AT_STATX_DONT_SYNC`, an empty mask) shows the short one. Rejected: only under the file's key, missing one before the grant.
     +
    -+**They read the attributes again beside a later request.** Attributes from before another node's close would hide that close from a `read()` called after it, whose `GETATTR` is among the answers dropped (issue #478), so when a later request waits for the attributes, or in a lapse, the daemon reads them once more before it answers. The second read goes out once the `Txn` landed, so it holds the call's own change; it shares the later requests' fetch by the rule above, but only they hold it back, not a `READ` or `WRITE`, and one that fails leaves the answer a success, from the attributes held. Beside a later `LOOKUP` that may name the file, a `LINK`'s and a truncating `CREATE`'s attributes get no timeout instead. With no such request nothing is read twice. A truncating `CREATE` that [registers its open again](metastore-keys.md) after the file's owner failed answers from that read, and waits as an open does for one that no later request overtakes. Beside a `SETATTR`, that one `read()` can still miss another node's write that left the size alone: the kernel drops pages at this answer only for a new size, and the `GETATTR` whose `mtime` would drop them is the answer it may discard.
    ++**They read the attributes again beside a later request.** Attributes from before another node's close would hide that close from a `read()` called after it, whose `GETATTR` is among the answers dropped (issue #478), so when a later request waits for the attributes, or in a lapse, the daemon reads them once more before it answers. The second read goes out once the `Txn` landed, so it holds the call's own change; it shares the later requests' fetch by the rule above, but only they hold it back, not a `READ` or `WRITE`, and one that fails leaves the answer a success, from the attributes held. Then, and beside a later `LOOKUP` that may name the file, a `LINK`'s and a truncating `CREATE`'s attributes get no timeout, so the next `read` or `stat` asks again. With no such request nothing is read twice. A truncating `CREATE` that [registers its open again](metastore-keys.md), after the file's owner failed or a daemon restarted, answers from that read by the same rules.
    ++
    ++**What stays open is one `read()` made beside such a call; the next is right.** Beside any `SETATTR` it can miss another node's write that left the size alone: the kernel drops pages at this answer only for a new size, and the `GETATTR` whose `mtime` would drop them is the answer it may discard. Beside a `SETATTR` of the size it misses that write each time, and can miss one that grew the file: when the reader's thread runs before the caller's, or its `GETATTR` was answered while the `SETATTR` was still at the store. A `WRITE`, `fallocate` or `copy_file_range` on the node does the same without carrying attributes, as each moves `attr_version` ([old handles](old-handles.md#what-step-4-leaves-open)). Rejected: writing the `SETATTR`'s answer a loop pass after the others, which narrows the window of an unchanged size but not a truncate's.
     
      ## docs/operator/concepts/guarantees.md ##
     @@ docs/operator/concepts/guarantees.md: line is linked; this page says what to expect.
        file while it writes, of the same kind the readers take (`flock` and `fcntl` locks never conflict); that
        includes `truncate`, `chmod`, `chown`, `touch`, `fallocate`, `copy_file_range` and opening with
        `O_TRUNC`. No mount option turns it off. ([Locks](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/cache-coherence.md#locks))
    -+  Without a lock, a `chmod`, `chown` or `touch` on the reader's node can hide another node's close from one
    -+  `read` made at that moment through a file already open, if the close left the size unchanged; the next
    -+  `read` sees it.
    ++  Without a lock, any change of the file by another process on the reader's node (a write, `truncate`,
    ++  `fallocate`, `copy_file_range`, `chmod`, `chown`, `touch`), and more rarely an `ln` or a `stat` of it, can
    ++  hide another node's close from one `read` made at that moment through a file already open; the next `read`
    ++  sees it.
      - **`sendfile`, `splice` and `mmap` can give old bytes of a file another node changed,** even under the
        file's lock, when the program opened the file before that change. The Linux kernel hands them the pages
        the node has in memory, and does not check first whether the file changed, as it does before a `read`. If
    @@ internal/fsclient/attrs.go: func (m *Machine) stale(o *op, ino uint64) bool {
     +	if m.left > 0 && !m.overtaken(ino, o.seq) {
     +		return true
      	}
    -+	o.left, o.step, o.got = ino, stepShown, [len(o.got)]got{}
    ++	o.left, o.step = ino, stepShown
     +	m.fetch(o, ino, false, out)
      	return false
      }
    @@ internal/fsclient/attrs.go: func (m *Machine) stale(o *op, ino uint64) bool {
     +// file since gone, or a Read that failed, leaves o the attributes held.
     +func (m *Machine) tookShown(o *op, out *Output) bool {
     +	if o.errno != 0 {
    -+		o.errno = 0
    ++		o.errno, o.got[0] = 0, got{}
     +		return true
     +	}
     +	if !m.current(o, out) {
    @@ internal/fsclient/attrs.go: func (m *Machine) stale(o *op, ino uint64) bool {
     +}
     +
     +// landedEntry is the entry of ino, a file there before o, whose Txn landed. Its attributes get no timeout
    -+// beside a later LOOKUP that may name ino, whose answer the kernel drops: the next stat or read asks again.
    ++// beside a later LOOKUP that may name ino, whose answer the kernel drops, or when showable's read failed: the
    ++// next stat or read asks again.
     +func (m *Machine) landedEntry(o *op, ino uint64, a *meta.Attr) fuseproto.Entry {
     +	e := m.entry(ino, a)
    -+	if m.looking(o.seq) {
    ++	if m.looking(o.seq) || o.step == stepShown && !o.got[0].ok {
     +		e.AttrValid, e.AttrValidNsec = 0, 0
     +	}
     +	return e
    @@ internal/fsclient/attrs.go: func (m *Machine) stale(o *op, ino uint64) bool {
      // attributes it fetched. It first hands them to the requests riding on an earlier fetch of the
      // same attributes. When they are stale, o waits for another's fetch of them sent after its own, or
      // fetches them again. A file other requests keep coming for has no round trip free of them, so
    +@@ internal/fsclient/attrs.go: func (m *Machine) stale(o *op, ino uint64) bool {
    + // first: the riders sent after o answer here, before o, and the rest after o's reply. The kernel
    + // drops an attribute answer with every one sent before it (attr_version), and a reader whose
    + // answer it drops reads on from its cache, so the answer it takes must have dropped the pages by
    +-// then. While the session lease has lapsed o waits, parked, for Leased, which fetches again: the
    +-// mount holds the requests read since (Mount.Request), which stale does not see, and an answer
    +-// from before the lapse would have the kernel drop theirs.
    ++// then. Only a SETATTR of the size answers before them all: until its answer the kernel takes no
    ++// attributes of the file (FUSE_I_SIZE_UNSTABLE). While the session lease has lapsed o waits, parked,
    ++// for Leased, which fetches again: the mount holds the requests read since (Mount.Request), which
    ++// stale does not see, and an answer from before the lapse would have the kernel drop theirs.
    + func (m *Machine) current(o *op, out *Output) bool {
    + 	if m.lapsed(o) {
    + 		return false
     @@ internal/fsclient/attrs.go: func (m *Machine) current(o *op, out *Output) bool {
    - 	return false
    + 	ino, dir := attrWait(o)
    + 	m.share(o, ino, dir)
    + 	if !m.stale(o, ino) {
    +-		m.runWoken(o.seq, out)
    ++		if !resizes(o) {
    ++			m.runWoken(o.seq, out)
    ++		}
    + 		return true
    + 	}
    + 	o.rides = m.sharer(o, ino, dir)
    +@@ internal/fsclient/attrs.go: func (m *Machine) lapsed(o *op) bool {
    + 	return true
      }
      
     -// attrWait is the inode whose attributes o waits for to answer a LOOKUP or GETATTR, and whether
    @@ internal/fsclient/attrs.go: func (m *Machine) current(o *op, out *Output) bool {
      	}
      	return 0, false
      }
    +@@ internal/fsclient/attrs.go: func (m *Machine) unride(ino uint64, dir bool, out *Output) {
    + 	m.runWoken(0, out)
    + }
    + 
    +-// runWoken runs the requests share or unride woke that the machine read after request seq, each
    +-// once. Each that answers runs those read after it first, so they answer latest-read first.
    ++func resizes(o *op) bool {
    ++	return o.req.Opcode == fuseproto.OpSetattr && o.req.Setattr.Valid&fuseproto.AttrSize != 0
    ++}
    ++
    ++// runWoken runs the requests share or unride woke that the machine read after request seq, or that set
    ++// the size, each once. Each that answers runs those read after it first, so they answer latest-read first.
    + func (m *Machine) runWoken(seq uint64, out *Output) {
    + 	for i := 0; i < len(m.ops); {
    +-		if p := m.ops[i]; p.woken && p.seq > seq {
    ++		if p := m.ops[i]; p.woken && (p.seq > seq || resizes(p)) {
    + 			p.woken = false
    + 			m.run(p, out)
    + 			i = 0
     @@ internal/fsclient/attrs.go: func (m *Machine) handOut(o *op, n *node, ino uint64, create bool, out *Output)
      		n.lookups++
      		a := shown(n)
      		e := m.entry(ino, &a)
    -+		if o.trunc {
    ++		if o.trunc || o.unheard || o.replayed {
     +			e = m.landedEntry(o, ino, &a)
     +		}
      		out.Replies = fuseproto.AppendCreate(out.Replies, o.req.Unique, &e, fuseproto.Open{Fh: fh, Flags: flags})
    @@ internal/fsclient/killpriv_test.go: func TestAnOTruncCreateOfAnotherNodesFileDro
      		other.ok(other.write(ino, fh, 0, pattern(c.size)))
      		other.ok(other.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
     
    - ## internal/fsclient/lapseattrs_test.go ##
    -@@ internal/fsclient/lapseattrs_test.go: package fsclient
    - 
    - import (
    - 	"bytes"
    + ## internal/fsclient/landedattrs_test.go (new) ##
    +@@
    ++package fsclient
    ++
    ++import (
     +	"encoding/binary"
     +	"fmt"
     +	"slices"
    - 	"testing"
    - 
    - 	"github.com/nvcnvn/rock-solid/internal/core"
    -@@ internal/fsclient/lapseattrs_test.go: func TestAnAttributeAnswerHeldInALapseEndsWithTheNextSession(t *testing.T) {
    - 		t.Errorf("%d requests still in hand", h.m.Pending())
    ++	"testing"
    ++
    ++	"github.com/nvcnvn/rock-solid/internal/fuseproto"
    ++	"github.com/nvcnvn/rock-solid/internal/meta"
    ++)
    ++
    ++// cutting sends an open(2) with O_CREAT and O_TRUNC of f and answers it up to its cut's Txn.
    ++func (h *mount) cutting(ino uint64) (r fuseproto.Request, u uint64, cut TxnSend) {
    ++	h.t.Helper()
    ++	r, u = h.openThere(oTrunc)
    ++	for len(h.sent) == 0 || !truncates(h, ino)(h.sent[0].Txn) {
    ++		h.answerNext()
    ++	}
    ++	return r, u, h.takeSent()[0]
    ++}
    ++
    ++// landed sends r and answers it up to its Txn, which lands; a stat comes before its answer.
    ++func (h *mount) landed(ino uint64, r fuseproto.Request) uint64 {
    ++	u := h.send(r)
    ++	h.settleToTxn()
    ++	txn := h.takeSent()[0]
    ++	h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
    ++	h.take()
    ++	h.answerTxn(txn)
    ++	h.serve()
    ++	return u
    ++}
    ++
    ++func linkOf(ino uint64) fuseproto.Request {
    ++	return fuseproto.Request{Opcode: fuseproto.OpLink, NodeID: meta.RootInode, OldNodeID: ino, Name: []byte("g")}
    ++}
    ++
    ++// Requests that take one fetch are answered latest-sent first, but a SETATTR of the size before them all: until
    ++// its answer the kernel drops every other. That holds whether they take its fetch or it takes a later stat's.
    ++func TestASetattrOfTheSizeIsAnsweredBeforeTheLaterStats(t *testing.T) {
    ++	for _, resize := range []bool{true, false} {
    ++		for _, overtaken := range []bool{true, false} {
    ++			t.Run(fmt.Sprintf("of the size %v, takes a later stat's fetch %v", resize, overtaken), func(t *testing.T) {
    ++				h, ino := closedFile(t)
    ++				s := fuseproto.Setattr{Valid: fuseproto.AttrMode, Mode: 0o640}
    ++				if resize {
    ++					s = fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: 4096}
    ++				}
    ++				set := h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: s})
    ++				h.settleToTxn()
    ++				stat := h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
    ++				h.answerTxn(h.takeSent()[0])
    ++				h.serve()
    ++				h.answerNext()
    ++				if overtaken {
    ++					stat = h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
    ++				}
    ++				h.replies = nil
    ++				h.settle()
    ++				var order []uint64
    ++				for _, b := range h.replies {
    ++					if u := binary.LittleEndian.Uint64(b[8:]); u == set || u == stat {
    ++						order = append(order, u)
    ++					}
    ++				}
    ++				want := []uint64{stat, set}
    ++				if resize {
    ++					want = []uint64{set, stat}
    ++				}
    ++				if !slices.Equal(order, want) {
    ++					t.Errorf("answered %v, want %v: the SETATTR is %d", order, want, set)
    ++				}
    ++			})
    ++		}
    ++	}
    ++}
    ++
    ++// The attributes a chmod or link reads again are too old once a later stat came after that read was served,
    ++// as another node may have closed the file in between.
    ++func TestAttributesReadAgainAreReadOnceMoreWhenALaterStatOvertakesThem(t *testing.T) {
    ++	chmod := func(ino uint64) fuseproto.Request {
    ++		return fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrMode, Mode: 0o640}}
    ++	}
    ++	for name, req := range map[string]func(uint64) fuseproto.Request{"chmod": chmod, "link": linkOf} {
    ++		t.Run(name, func(t *testing.T) {
    ++			h, ino := closedFile(t)
    ++			u := h.landed(ino, req(ino))
    ++			h.servedThen(ino, h.take(), func() { h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino}) })
    ++			h.held = false
    ++			h.settle()
    ++			var a fuseproto.Attr
    ++			if name == "link" {
    ++				a = h.entry(u).Attr
    ++			} else {
    ++				_, _, a, _ = fuseproto.DecodeAttrOut(h.ok(u))
    ++			}
    ++			if a.Size != closedSize {
    ++				t.Errorf("answered size %d beside a stat sent after a close of %d", a.Size, closedSize)
    ++			}
    ++		})
    ++	}
    ++}
    ++
    ++// Nor are they an answer once the lease ran out and runs again: the mount holds the requests that came in the
    ++// lapse, which may follow another node's close.
    ++func TestAttributesReadAgainBeforeALapseAreNoAnswerAfterIt(t *testing.T) {
    ++	h, ino := closedFile(t)
    ++	u := h.landed(ino, linkOf(ino))
    ++	h.servedThen(ino, h.take(), func() { h.m.left = 0 })
    ++	h.m.left = meta.SessionLease
    ++	h.m.Leased(&h.ctx, &h.out)
    ++	h.serve()
    ++	if h.answered(u) {
    ++		t.Errorf("answered with size %d, read before the lapse and a close of %d", h.entry(u).Attr.Size, closedSize)
    ++	}
    ++}
    ++
    ++// A CREATE with O_TRUNC that registers its open again is not answered in a lapse with what the registration read.
    ++func TestACreateRegisteredAgainIsNotAnsweredInALapse(t *testing.T) {
    ++	h, ino := closedFile(t)
    ++	_, u, cut := h.cutting(ino)
    ++	h.m.Reclaim(nil)
    ++	h.answerTxn(cut)
    ++	h.serve()
    ++	h.servedThen(ino, h.take(), func() { h.m.left = 0 })
    ++	if h.answered(u) {
    ++		t.Errorf("answered in the lapse, with size %d after a close of %d", h.entry(u).Attr.Size, closedSize)
    ++	}
    ++}
    ++
    ++// One whose file's owner fails once more meanwhile still answers with what its last registration read.
    ++func TestACreateRegisteredTwiceAgainShowsAnotherNodesClose(t *testing.T) {
    ++	h, ino := closedFile(t)
    ++	_, u, cut := h.cutting(ino)
    ++	h.m.Reclaim(nil)
    ++	h.answerTxn(cut)
    ++	h.serve()
    ++	h.m.Reclaim(nil)
    ++	h.closes(ino)
    ++	h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
    ++	h.held = false
    ++	h.settle()
    ++	if e := h.entry(u); e.Attr.Size != closedSize {
    ++		t.Errorf("answered size %d beside a stat sent after a close of %d", e.Attr.Size, closedSize)
    ++	}
    ++}
    ++
    ++// One is answered though a READ of the file and a LOOKUP come in every round trip, and as the LOOKUP not yet
    ++// answered may name the file, its attributes get no timeout.
    ++func TestACreateRegisteredAgainIsAnsweredThoughReadsAndLookupsKeepComing(t *testing.T) {
    ++	h := newMount(t, Config{})
    ++	ino, fh := h.create(meta.RootInode, "f")
    ++	h.ok(h.write(ino, fh, 0, words(1, 0, 4096)))
    ++	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
    ++	h.held = true
    ++	_, u, cut := h.cutting(ino)
    ++	h.m.Reclaim(nil)
    ++	h.answerTxn(cut)
    ++	h.serve()
    ++	for range 8 {
    ++		reads := h.take()
    ++		h.send(fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: ino, Fh: fh, Size: 4096})
    ++		h.send(fuseproto.Request{Opcode: fuseproto.OpLookup, NodeID: meta.RootInode, Name: []byte("other")})
    ++		for _, rd := range reads {
    ++			h.answerRead(rd)
    ++			h.serve()
    ++		}
    ++		if h.answered(u) {
    ++			if e := h.entry(u); e.AttrValid != 0 || e.AttrValidNsec != 0 {
    ++				t.Error("its attributes got a timeout beside a later LOOKUP")
    ++			}
    ++			return
    ++		}
    ++	}
    ++	t.Fatal("no answer in 8 round trips")
    ++}
    ++
    ++// A CREATE with O_TRUNC resent after a restart, whose first send cut the file, shows another node's close from
    ++// before a later stat, whether that close came before its registration was sent or after it was served.
    ++func TestAResentCreateThatCutItsFileShowsAnotherNodesClose(t *testing.T) {
    ++	for _, registered := range []bool{false, true} {
    ++		t.Run(fmt.Sprintf("registered before the close %v", registered), func(t *testing.T) {
    ++			h, ino := closedFile(t)
    ++			r, u, cut := h.cutting(ino)
    ++			h.apply(cut.Txn)
    ++			// Another node writes 5 bytes since, so the resent CREATE cuts again, and hears that it had.
    ++			a := h.attr(ino)
    ++			a.Size, a.Mtime, a.Ctime = 5, a.Mtime+1, a.Ctime+1
    ++			h.setAttr(ino, a)
    ++			h.reads, h.sent, h.openers = nil, nil, nil
    ++			h.restart()
    ++			r.Unique = u
    ++			u = h.resend(r)
    ++			for !slices.ContainsFunc(h.m.ops, func(o *op) bool { return o.step == stepReread && o.pending > 0 }) {
    ++				h.answerNext()
    ++			}
    ++			for h.regs = nil; registered && len(h.regs) == 0; {
    ++				h.answerNext()
    ++			}
    ++			h.servedThen(ino, h.take(), func() { h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino}) })
    ++			h.held = false
    ++			h.settle()
    ++			if e := h.entry(u); e.Attr.Size != closedSize {
    ++				t.Errorf("answered size %d beside a stat sent after a close of %d", e.Attr.Size, closedSize)
    ++			}
    ++		})
    ++	}
    ++}
    +
    + ## internal/fsclient/lapseattrs_test.go ##
    +@@ internal/fsclient/lapseattrs_test.go: func TestACreateOfAFileAlreadyThereIsNotAnsweredInALapse(t *testing.T) {
    + 		})
      	}
      }
     +
     +// A read called after another node's close sees it though a SETATTR of the file on the reader's node is
     +// answered only then, with the lease running and with it out:
    -+//   - a process keeps f, 4096 bytes, open; another sets its times, and the Txn lands;
    ++//   - a process keeps f, 4096 bytes, open; another sets its times, or its size to 4096, and the Txn lands;
     +//   - another node writes 8192 bytes over f and closes it;
     +//   - the first process reads f, and the kernel sends a GETATTR;
     +//   - the Txn's answer comes, then the GETATTR is served.
     +//
    -+// The kernel takes a SETATTR's attributes unchecked and then drops the GETATTR's answer.
    ++// The kernel takes a SETATTR's attributes unchecked and then drops the GETATTR's answer. One of the size has it
    ++// drop every other answer until its own, so its own comes first.
     +func TestAReadSeesACloseThoughASetattrIsAnsweredAfterIt(t *testing.T) {
    -+	for _, lapse := range []bool{false, true} {
    -+		t.Run(fmt.Sprintf("lease out %v", lapse), func(t *testing.T) {
    ++	const set = 5e18
    ++	for _, c := range []struct {
    ++		name  string
    ++		call  func(q *sim.Process)
    ++		lapse bool
    ++		// rides has the GETATTR's own fetch answered first, so that it waits for the SETATTR's.
    ++		rides bool
    ++	}{
    ++		{"utimes", func(q *sim.Process) { q.Utimes(set) }, false, false},
    ++		{"utimes, the lease out", func(q *sim.Process) { q.Utimes(set) }, true, false},
    ++		{"utimes, one fetch for both", func(q *sim.Process) { q.Utimes(set) }, false, true},
    ++		{"truncate", func(q *sim.Process) { q.Truncate(sim.PageSize) }, false, false},
    ++		{"truncate, one fetch for both", func(q *sim.Process) { q.Truncate(sim.PageSize) }, false, true},
    ++	} {
    ++		t.Run(c.name, func(t *testing.T) {
     +			old, fresh := bytes.Repeat([]byte{1}, sim.PageSize), bytes.Repeat([]byte{2}, 2*sim.PageSize)
     +			h := newMount(t, Config{})
     +			ino, fh := h.create(meta.RootInode, "f")
    @@ internal/fsclient/lapseattrs_test.go: func TestAnAttributeAnswerHeldInALapseEnds
     +			h.kernel(k, -1)
     +
     +			now = 2 * cacheTime
    -+			const set = 5e18
     +			h.held = true
    -+			q.Utimes(set)
    ++			c.call(q)
     +			h.kernel(k, 1)
     +			h.settleToTxn()
     +			txn := h.takeSent()[0]
     +			landed := h.apply(txn.Txn)
    -+			if a := h.attr(ino); a.Mtime != set {
    -+				t.Fatalf("the utimes stored mtime %d", a.Mtime)
    -+			}
     +			h.data[ino] = fresh
     +			a := h.attr(ino)
     +			a.Size, a.Mtime, a.Ctime = uint64(len(fresh)), a.Mtime+1e9, a.Ctime+1
    @@ internal/fsclient/lapseattrs_test.go: func TestAnAttributeAnswerHeldInALapseEnds
     +			if !ok {
     +				t.Fatal("the read after the timeout sent no GETATTR")
     +			}
    -+			if lapse {
    ++			if c.lapse {
     +				h.m.left = 0
     +			} else {
     +				h.frame(k, getattr)
    @@ internal/fsclient/lapseattrs_test.go: func TestAnAttributeAnswerHeldInALapseEnds
     +			h.m.TxnDone(&h.ctx, txn.Token, &landed, nil, &h.out)
     +			h.serve()
     +			h.deliver(k)
    -+			h.reads = append(h.reads, getattrs...)
    ++			if c.rides {
    ++				h.reads = append(getattrs, h.reads...)
    ++			} else {
    ++				h.reads = append(h.reads, getattrs...)
    ++			}
     +			h.held = false
    -+			if lapse {
    ++			if c.lapse {
     +				h.m.left = meta.SessionLease
     +				h.m.Leased(&h.ctx, &h.out)
     +				h.serve()
    @@ internal/fsclient/lapseattrs_test.go: func TestAnAttributeAnswerHeldInALapseEnds
     +// Each answer that carries a file's attributes shows another node's close once a stat of the file came
     +// after it, and what its own call set: a chmod's and a utimes' SETATTR, a LINK, and a CREATE with
     +// O_TRUNC that finds the file. It succeeds though its second read fails, and beside no later request
    -+// it reads nothing more. Beside a later LOOKUP that has not read its name, an entry's attributes get no timeout.
    ++// it reads nothing more. An entry's attributes get no timeout when that read fails, or beside a later LOOKUP that
    ++// has not read its name.
     +func TestAnAnswerWithAttributesIsReadAgainOnlyBesideALaterRequest(t *testing.T) {
     +	const newSize = 8192
     +	const none, stat, failing, lookup = "nothing", "a stat", "a stat, and a read that fails", "a LOOKUP"
    @@ internal/fsclient/lapseattrs_test.go: func TestAnAttributeAnswerHeldInALapseEnds
     +				h.settle()
     +				var got fuseproto.Attr
     +				var err error
    -+				timeout := later != lookup
    ++				lasts := later == none || later == stat
    ++				timeout := lasts
     +				if b := h.ok(u); c.req(ino).Opcode == fuseproto.OpSetattr {
     +					_, _, got, err = fuseproto.DecodeAttrOut(b)
     +				} else {
    @@ internal/fsclient/lapseattrs_test.go: func TestAnAttributeAnswerHeldInALapseEnds
     +					e, err = fuseproto.DecodeEntry(b[:128])
     +					got, timeout = e.Attr, e.AttrValid != 0 || e.AttrValidNsec != 0
     +				}
    -+				if err != nil || !c.own(&got) || later == stat && got.Size != newSize || timeout != (later != lookup) {
    ++				if err != nil || !c.own(&got) || later == stat && got.Size != newSize || timeout != lasts {
     +					t.Errorf("answered %+v, a timeout %v, %v", got, timeout, err)
     +				}
     +				if after != 0 {
    @@ internal/fsclient/lapseattrs_test.go: func TestAnAttributeAnswerHeldInALapseEnds
     +	ino, fh := h.create(meta.RootInode, "f")
     +	h.ok(h.write(ino, fh, 0, words(1, 0, 4096)))
     +	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
    -+	answered := func(u uint64) bool {
    -+		return slices.ContainsFunc(h.replies, func(b []byte) bool { return binary.LittleEndian.Uint64(b[8:]) == u })
    -+	}
     +	h.held = true
     +	u := h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrMode, Mode: 0o640}})
     +	h.settleToTxn()
     +	txn := h.takeSent()[0]
     +	var stats [3]uint64
     +	more := func(round int) {
    -+		if i := round % len(stats); stats[i] == 0 || answered(stats[i]) {
    ++		if i := round % len(stats); stats[i] == 0 || h.answered(stats[i]) {
     +			stats[i] = h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
     +		}
     +		h.send(fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: ino, Fh: fh, Size: 4096})
    @@ internal/fsclient/lapseattrs_test.go: func TestAnAttributeAnswerHeldInALapseEnds
     +			h.answerRead(rd)
     +			h.serve()
     +		}
    -+		if answered(u) {
    ++		if h.answered(u) {
     +			return
     +		}
     +	}
    @@ internal/fsclient/ns.go: func (m *Machine) create(o *op, out *Output) {
      		m.handOut(o, n, o.child, true, out)
      	case createRegistered:
     -		if m.older(o, o.child) {
    -+		if m.older(o, o.child) || o.unheard && m.stale(o, o.child) {
    ++		there := o.unheard || o.replayed
    ++		if there && m.lapsed(o) {
    ++			return
    ++		}
    ++		if m.older(o, o.child) || there && m.overtaken(o.child, o.fetch) {
      			m.opening(o, o.child, out)
      			return
      		}
    @@ internal/fsclient/ns.go: func (m *Machine) create(o *op, out *Output) {
      			m.fail(o, ESTALE, out)
      			return
      		}
    -+		if o.unheard {
    ++		if there {
     +			m.took(o, o.child)
     +		}
      		m.handOut(o, m.node(o.child), o.child, true, out)
```
