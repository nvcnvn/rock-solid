package meta

import "testing"

// Review (dumps), blocker: pass_slots counts each read of a slot, so a slot whose purge list takes several runs
// (more than PurgeRun entries) is counted once a run, and a pass over 5 slots (the root's and slotsOwner's 4) reports 7.
func TestReviewDumpsAPassCountsEachSlotOnce(t *testing.T) {
	const slots = 4
	o, call, _ := slotsOwner(t, slots)
	var ops []Op
	for i := uint64(0); i < 3*PurgeRun; i++ {
		ops = append(ops, Put(mustKey(&Key{Space: SpaceFS, Volume: 1, Inode: 2 << SeqBits, Tag: SlotPurge, ID: 2<<SeqBits | (3 + i)}), AppendPurge(nil, Purge{Start: 0, End: 1})))
	}
	o.c.txn(o.l, Txn{Ops: ops}, 99)
	o.c.settle()
	for range 3000 {
		call()
		if n, _ := o.sv.PurgerPass(o.c.n[o.l].s.group); n != 0 {
			if n != slots+1 {
				t.Fatalf("the first whole pass over %d slots reads %d", slots+1, n)
			}
			return
		}
	}
	t.Fatal("no pass ended in 3000 calls")
}
