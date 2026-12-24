package meta

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
)

// A truncate's range merged with a settle's entry that names no space keeps every chunk and byte of the truncate's,
// is no settle, and reads back.
func TestReviewAMergeWithAnEntryThatNamesNoSpaceLosesNothing(t *testing.T) {
	offs := []uint64{0, 1, core.ChunkSize - 1}
	n, empties := 0, 0
	for end := range uint64(6) {
		for lo := range end + 1 {
			for hi := lo; hi <= end; hi++ {
				a := Attr{AllocEnd: end, HoleLo: lo, HoleHi: hi}
				if lo == hi {
					a.HoleLo, a.HoleHi = 0, 0
				}
				for ec := range uint64(8) {
					for _, eo := range offs {
						size := ec*core.ChunkSize + eo
						e := a.Allocated(size)
						if e.Settles = true; !e.empty() {
							continue
						}
						empties++
						if d, err := DecodePurge(AppendPurge(nil, e)); err != nil || d != e {
							t.Fatalf("%+v reads as %+v, %v", e, d, err)
						}
						for c := range ec + 1 {
							for _, o := range offs {
								to := c*core.ChunkSize + o
								if to > size {
									continue
								}
								q := a.Allocated(to)
								m := q.Merge(e)
								n++
								got := map[uint64]bool{}
								for k := range m.Count() {
									got[m.Chunk(k)] = true
								}
								for k := range q.Count() {
									if !got[q.Chunk(k)] {
										t.Fatalf("%+v merged with %+v is %+v, without chunk %d", q, e, m, q.Chunk(k))
									}
								}
								if m.Settles || m.Start != q.Start || m.empty() != q.empty() {
									t.Fatalf("%+v merged with %+v is %+v", q, e, m)
								}
								if d, err := DecodePurge(AppendPurge(nil, m)); !m.empty() && (err != nil || d != m) {
									t.Fatalf("%+v merged with %+v is %+v, which reads as %+v, %v", q, e, m, d, err)
								}
							}
						}
					}
				}
			}
		}
	}
	t.Logf("%d merges with %d entries", n, empties)
}

// The purger names a file by what holds its purge now: an entry it left for a chunk, which another version then replaced
// by one it cannot read, and one it could not read that was replaced by one it can.
func TestReviewAnEntryReplacedIsNamedByWhatItIsNow(t *testing.T) {
	const file = leftSlot | 3
	names := func(r *leftRig) (left, unread bool) {
		r.call(r.l, func(ctx *core.Context, _ *Output) {
			_, left = r.sv.OldestLeft(ctx, r.n[r.l].s.group)
			_, unread = r.sv.OldestUnread(ctx, r.n[r.l].s.group)
		})
		return left, unread
	}
	t.Run("left, then unreadable", func(t *testing.T) {
		r := newLeftRig(t, func(PurgePunch) bool { return true }, map[uint64]Purge{file: {End: 1}})
		r.turns(5, PurgeIdle)
		r.txn(r.l, Txn{Ops: []Op{Put(leftEntry(file), []byte{1, 2, 3})}}, 2)
		r.settle()
		r.until(r.now + 3*PurgeRetry)
		if left, unread := names(r); left || !unread {
			t.Errorf("an entry that cannot be read is named as left for a chunk: %v, as unread: %v", left, unread)
		}
	})
	t.Run("unreadable, then left", func(t *testing.T) {
		r := newLeftRig(t, func(PurgePunch) bool { return true }, nil)
		r.txn(r.l, Txn{Ops: []Op{Put(leftEntry(file), []byte{1, 2, 3})}}, 2)
		r.settle()
		r.until(r.now + PurgeRetry)
		r.txn(r.l, Txn{Ops: []Op{Put(leftEntry(file), AppendPurge(nil, Purge{End: 1}))}}, 3)
		r.settle()
		r.until(r.now + 3*PurgeRetry)
		if left, unread := names(r); !left || unread {
			t.Errorf("an entry left for a chunk is named as left: %v, as unread: %v", left, unread)
		}
	})
}

// Files whose entries cannot be read take no room from the ones left for a chunk: those are named and tried again
// after PurgeRetry alone, not on every pass.
func TestReviewUnreadEntriesCrowdOutNoLeftOne(t *testing.T) {
	const file = leftSlot | 9
	r := newLeftRig(t, func(PurgePunch) bool { return true }, nil)
	r.sv.remember = 2
	r.txn(r.l, Txn{Ops: []Op{Put(leftEntry(leftSlot|1), []byte{1}), Put(leftEntry(leftSlot|2), []byte{1}), Put(leftEntry(file), AppendPurge(nil, Purge{End: 1}))}}, 2)
	r.settle()
	r.turns(5, PurgeIdle)
	r.sent = nil
	r.turns(20, PurgeIdle)
	if p, ok := r.oldest(); !ok || p.Inode != file {
		t.Errorf("the purger names %+v, %v as left for a chunk", p, ok)
	}
	if len(r.sent) > 0 {
		t.Errorf("the stuck chunk was tried %d times within PurgeRetry", len(r.sent))
	}
}

// A Txn that merges with, or frees over, an entry that names no space commits between the purger's read of the entry and
// its removal: the removal takes nothing, and what the Txn put is punched whole. Unchecked, the removal drops it.
func TestReviewARemovalSparesWhatReplacedAnEntryThatNamesNoSpace(t *testing.T) {
	for _, planted := range []bool{false, true} {
		for _, deleted := range []bool{false, true} {
			e := Purge{Start: core.ChunkSize, End: 1, Settles: true}
			o := newOwner(t, regPlants{})
			o.sv.pplant.uncheckedRemoval = planted
			a := Attr{Mode: ModeFile, Nlink: 1, Size: core.ChunkSize, AllocEnd: 1}
			key := mustKey(&Key{Space: SpaceFS, Volume: 1, Inode: regFile, Tag: InodeAttr})
			o.c.txn(o.l, Txn{Ops: []Op{Put(key, AppendAttr(nil, &a)), Put(mustKey(purgeOf(regFile)), AppendPurge(nil, e))}}, 3)
			o.c.settle()
			f, b := FS{Volume: 1}, a
			b.Size = 0
			if deleted {
				a.Nlink = 0
				o.c.txn(o.l, Txn{Ops: []Op{Put(key, AppendAttr(nil, &a))}}, 4)
				o.c.settle()
				if err := f.Free(regFile, &a, &e); err != nil {
					t.Fatal(err)
				}
			} else if err := f.Truncate(regFile, &a, &b, &e); err != nil {
				t.Fatal(err)
			}
			o.c.txn(o.l, f.Txn, 5)
			var ps []PurgePunch
			o.c.call(o.l, func(ctx *core.Context, out *Output) { o.sent, ps = o.sv.Purge(ctx, o.c.n[o.l].s, out, o.sent[:0], nil) })
			if len(o.sv.pending) != 1 || len(ps) != 0 {
				t.Fatalf("the purger proposed %d Txns and punched %+v, want the removal of the entry it read", len(o.sv.pending), ps)
			}
			o.c.settle()
			if ans := o.c.answer(o.l, 5); ans.Err != nil || ans.Result.FailedCheck >= 0 {
				t.Fatalf("the Txn was answered %+v", ans)
			}
			if stays := o.has(purgeOf(regFile)); stays == planted {
				t.Fatalf("planted %v, deleted %v: the entry stays: %v", planted, deleted, stays)
			}
			if planted {
				continue
			}
			for _, pt := range o.sv.pending {
				if a, ok := o.c.n[o.l].answers[pt.token]; ok {
					o.sv.purgeAnswered(&a)
					break
				}
			}
			o.c.call(o.l, func(ctx *core.Context, out *Output) { o.sent, _ = o.sv.Purge(ctx, o.c.n[o.l].s, out, o.sent[:0], nil) })
			o.c.now += PurgeIdle
			o.c.heartbeat()
			o.sv.hint(inodeAt{o.c.n[o.l].s.group, 1, regFile})
			if ps := o.run(); len(ps) != 1 || ps[0].Index != 0 || ps[0].Off != 0 {
				t.Fatalf("deleted %v: the purger punched %+v", deleted, ps)
			}
		}
	}
}

// The leader that read an entry that names no space, and its drain, is cut off with its removal under way: the next one
// drains the file again and removes the entry, or finds what a truncate made of it meanwhile and punches that.
func TestReviewANewLeaderReadsAnEntryThatNamesNoSpaceAnew(t *testing.T) {
	for _, cut := range []bool{false, true} {
		e := Purge{Start: core.ChunkSize, End: 1, Settles: true}
		o := newOwner(t, regPlants{})
		a := Attr{Mode: ModeFile, Nlink: 1, Size: core.ChunkSize, AllocEnd: 1}
		o.c.txn(o.l, Txn{Ops: []Op{Put(o.attrKey(regFile), AppendAttr(nil, &a)), Put(mustKey(purgeOf(regFile)), AppendPurge(nil, e))}}, 3)
		o.c.settle()
		o.c.cut[o.l] = true
		o.c.call(o.l, func(ctx *core.Context, out *Output) { o.sent, _ = o.sv.Purge(ctx, o.c.n[o.l].s, out, o.sent[:0], nil) })
		if len(o.sv.pending) != 1 {
			t.Fatalf("%d removals proposed", len(o.sv.pending))
		}
		o.failover(regPlants{})
		o.table(chunkstore.SessionTable{Next: 1})
		if !o.has(purgeOf(regFile)) {
			t.Fatal("the removal of a leader cut off went through")
		}
		want := 0
		if cut {
			f, b := FS{Volume: 1}, a
			b.Size, want = 0, 1
			if err := f.Truncate(regFile, &a, &b, &e); err != nil {
				t.Fatal(err)
			}
			o.c.txn(o.l, f.Txn, 5)
			o.c.settle()
		}
		o.c.now += PurgeIdle
		if ps := o.run(); len(ps) != want {
			t.Fatalf("cut %v: the new leader punched %+v", cut, ps)
		}
	}
}
