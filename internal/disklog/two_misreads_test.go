package disklog_test

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// twoMisreads is a short log, one start that misreads some of it, a start that reads every block well, and writes after each.
type twoMisreads struct {
	lane   string // the one whose newest rounds the first start may miss
	depth  int
	tail   int  // rounds of the lane behind the first checkpoint, or behind its first two
	mix    bool // the other lane has a round behind each
	base   bool // a checkpoint is there before
	since  int  // rounds of the lane between the two starts
	others int  // and of the other lane, before them
	passes int  // checkpoints after, taken by the first start, or by the second where negative
}

// twoWrite is an acknowledged write that has not been said to be lost, nor been missed by a start.
type twoWrite struct {
	idx uint32
	lsn uint64
}

type twoDisk struct {
	*harness
	twoMisreads
	other   string
	next    uint32
	writes  []twoWrite
	covered map[disklog.ManifestPos][]twoWrite
	records []core.LBA // of the lane, in order
	at      map[uint32]core.LBA
}

func entryOf(e disklog.Entry, idx uint32) bool {
	return (e.Kind == disklog.EntryWrite || e.Kind == disklog.EntryCopy) && e.Chunk == chunkOf(idx)
}

func (d *twoDisk) round(lane string, n int, blocks uint16) {
	at, from := len(d.eventsOf(disklog.Durable)), d.next
	for range n {
		idx := d.next
		d.next++
		switch lane {
		case "hot":
			d.submit(disklog.Hot, d.chunkWrite(idx, 0, blocks, uint64(idx)))
		case "cold":
			d.submit(disklog.Cold, d.chunkWrite(idx, 0, blocks, uint64(idx)))
		case "clean":
			d.submitCopy(d.copyItem(idx, blocks, d.geo.LBA(1, 3), uint64(idx)))
		case "merge 1":
			d.mergePiece(1, 1000+idx, int(blocks)*core.BlockSize, uint64(idx)) // replay hands it to nobody
		case "checkpoint":
			d.pass(false)
		}
	}
	d.run()
	for _, ev := range d.eventsOf(disklog.Durable)[at:] {
		if lane == d.lane {
			d.records = append(d.records, ev.LBA)
		}
		for _, e := range d.record(ev).Entries {
			for idx := from; idx < d.next; idx++ {
				if entryOf(e, idx) {
					d.writes = append(d.writes, twoWrite{idx, ev.LSN})
					d.at[idx] = ev.LBA
				}
			}
		}
	}
}

// pass takes a checkpoint of every write there is, which a round of the other lane names in a segment of its own, or none.
func (d *twoDisk) pass(named bool) {
	if err := d.log.BeginCheckpoint([]disklog.CheckpointIndex{{Owner: indexOwner, ReplayLSN: d.acked()}}); err != nil {
		d.t.Fatal(err)
	}
	if err := d.log.EndCheckpoint(&d.ctx, &d.out); err != nil {
		d.t.Fatal(err)
	}
	d.absorb()
	d.run()
	d.covered[d.log.Manifest()] = slices.Clone(d.writes)
	if named {
		d.log.NameNewest()
		d.round(d.other, 1, 40)
	}
}

// start opens the disk, or says it is refused, and is the writes that are gone with no word and those said to be lost.
func (d *twoDisk) start() (missed, lost []twoWrite, res *recovered) {
	res = d.recover(disklog.ModeOpen)
	if res.err != nil {
		return nil, nil, res
	}
	told := slices.Concat(res.lostRecords, res.outranked)
	d.writes = slices.DeleteFunc(d.writes, func(w twoWrite) bool {
		is := func(e disklog.Entry) bool { return entryOf(e, w.idx) }
		if slices.Contains(d.covered[res.manifest], w) || slices.ContainsFunc(res.replayed, func(ev disklog.Event) bool { return slices.ContainsFunc(ev.Entries, is) }) {
			return false
		}
		said := func(l disklog.LostRecord) bool { return l.LSN == w.lsn || slices.ContainsFunc(l.Entries, is) }
		if !slices.ContainsFunc(told, said) && (res.headerless == 0 || w.lsn < res.headerless) {
			missed = append(missed, w)
		} else {
			lost = append(lost, w)
		}
		return true
	})
	return missed, lost, res
}

func (d *twoDisk) crash() {
	d.wrong = nil
	d.crashLanding()
}

func (d *twoDisk) zeros(at []core.LBA) {
	d.wrong = map[core.LBA][]byte{}
	for _, b := range at {
		d.wrong[b] = make([]byte, core.BlockSize)
	}
}

// heads is the header and the first record of each segment in use.
func (d *twoDisk) heads() (at [][]core.LBA) {
	used, _ := d.usedSegments()
	for _, s := range used {
		at = append(at, []core.LBA{d.geo.LBA(s, 0), d.geo.LBA(s, 1)})
	}
	return at
}

// firstMisreads is what the first start may miss: the newest rounds of the lane, up to all of them, or but the first of those; or one or two segments whole.
func (d *twoDisk) firstMisreads() (sets [][]core.LBA) {
	for i := range d.records {
		sets = append(sets, d.records[i:])
	}
	heads := d.heads()
	for i := range heads {
		sets = append(sets, heads[i])
		for j := range i {
			sets = append(sets, slices.Concat(heads[i], heads[j]))
		}
	}
	return sets
}

func (m twoMisreads) build(t *testing.T, mem []byte) *twoDisk {
	cfg := mergeConfig(1)
	cfg.CommitDepth = m.depth
	d := &twoDisk{harness: slotHarness(t, 64, 40, cfg), twoMisreads: m, other: "hot", next: 1, covered: map[disklog.ManifestPos][]twoWrite{}, at: map[uint32]core.LBA{}}
	d.byLog, d.poolMem, d.poolBytes = true, mem, len(mem)
	if m.lane == "hot" {
		d.other = "cold"
	}
	d.round(d.other, 1, 1)
	d.round(m.lane, 1, 1)
	d.round(m.lane, 1, 1)
	if m.base {
		d.pass(false)
		d.log.NameNewest()
		d.round(d.other, 1, 1)
	}
	for i := 0; i < m.tail; i += m.depth {
		d.round(m.lane, min(m.depth, m.tail-i), 1)
		if m.mix {
			d.round(d.other, 1, 1)
		}
	}
	return d
}

// between is what the two starts and their owners do, false where one refuses the disk.
func (d *twoDisk) between(t *testing.T, first []core.LBA) bool {
	d.crashLanding()
	d.zeros(first)
	named := d.named()
	_, _, one := d.start()
	if one.err != nil || one.manifest != named && d.since+d.others > 0 {
		return false // It gives LSNs again that the checkpoint it misses covers, and the next start says nothing of those writes: not covered (lost-records.md).
	}
	for range d.others {
		d.round(d.other, 1, 1)
	}
	for range d.since {
		d.round(d.lane, 1, 1)
	}
	for range d.passes {
		d.pass(true)
	}
	d.crash()
	missed, _, two := d.start()
	if two.err != nil {
		return false
	}
	if len(missed) > 0 {
		t.Errorf("start 2 reads every block well and misses %v: %v", missed, two)
	}
	if d.passes < 0 {
		for range -d.passes {
			d.pass(true)
		}
		d.crash()
		if missed, _, three := d.start(); three.err != nil || len(missed) > 0 {
			t.Errorf("start 3 reads every block well and misses %v: %v, outranked %v", missed, three, lsnsOf(three.outranked))
			return false
		}
	}
	for _, lane := range []string{d.other, d.lane, d.other} {
		d.round(lane, 1, 1)
	}
	d.crashLanding()
	return true
}

// One start misreads the newest rounds of a lane or whole segments, of any lane, and the next reads all well. Once that one opened the disk, every later start that
// reads every block well does, with each write acknowledged that none said is lost. One that misreads the head of any segment or the lane's newest record refuses the disk
// or says what is gone, but for the newest write, which no record names.
func TestNoTwoMisreadsHideAnAcknowledgedWrite(t *testing.T) {
	const every = 41
	for _, lane := range []string{"hot", "cold", "clean", "checkpoint", "merge 1"} {
		t.Run(lane, func(t *testing.T) {
			t.Parallel()
			mem, n, opened := make([]byte, 12<<20), 0, 0
			for i := range 3 * 3 * 2 * 2 * 3 * 2 * 5 {
				m := twoMisreads{lane, 1 + i%3, 1 + i/3%3, i/9%2 == 1, i/18%2 == 1, i / 36 % 3, 3 * (i / 108 % 2), i/216 - 2}
				sets := m.build(t, mem).firstMisreads()
				for s, first := range sets {
					// Few, and so all of them: a checkpoint that covers the unseen rounds in part, or all behind one since, and two segments of which one names a checkpoint.
					few := m.depth < 3 && !m.mix && (m.since+m.others == 0 && (m.base && m.passes == 0 || !m.base && m.tail == 3 && m.passes == -1) ||
						m.since == 1 && m.others == 3 && m.base && m.tail == 3 && m.passes == 1)
					if n++; n%every != 0 && !few {
						continue
					}
					d := m.build(t, mem)
					if !d.between(t, first) {
						continue
					}
					opened++
					im, writes, since := d.image(nil), slices.Clone(d.writes), d.next-3
					for _, second := range append(d.heads(), d.records[len(d.records)-1:]) {
						d.load(im)
						d.writes = slices.Clone(writes)
						d.zeros(second)
						missed, lost, three := d.start()
						if slices.ContainsFunc(missed, func(w twoWrite) bool { return w != writes[len(writes)-1] }) {
							t.Errorf("%+v, first misread %d %v, then %v: gone with no word: %v: %v, outranked %v", m, s, first, second, missed, three, lsnsOf(three.outranked))
						}
						for _, w := range lost {
							if w.idx >= since && !slices.ContainsFunc(second, func(at core.LBA) bool { return d.at[w.idx]/64 == at/64 }) {
								t.Errorf("%+v, first misread %d %v, then %v: write %v, acknowledged since start 2 and not misread, is said to be lost: %v", m, s, first, second, w, three)
							}
						}
						d.crash()
						if missed, _, four := d.start(); four.err != nil || len(missed) > 0 {
							t.Errorf("%+v, first misread %d %v, then %v: the last start reads every block well and misses %v: %v", m, s, first, second, missed, four)
						}
					}
				}
				if t.Failed() {
					t.Fatalf("%+v", m)
				}
			}
			if opened < 50 {
				t.Errorf("%d of %d disks opened twice", opened, n/every)
			}
		})
	}
}

// The header alone of the segment that holds rounds a start did not see, which a checkpoint covers behind a newer round of the lane, reads as zeros at a later
// start. That one has every write acknowledged since.
func TestAHeaderInFrontOfUnseenRoundsThatACheckpointCoversMayReadAsZeros(t *testing.T) {
	for _, lane := range []string{"cold", "clean"} {
		for passes := 1; passes <= 2; passes++ {
			d := twoMisreads{lane: lane, depth: 1, tail: 3, base: true, since: 1, others: 3, passes: passes}.build(t, make([]byte, 12<<20))
			unseen := d.records[len(d.records)-2:]
			if !d.between(t, unseen) {
				t.Fatalf("setup: lane %s: the disk is refused before", lane)
			}
			d.zeros([]core.LBA{unseen[0] / 64 * 64})
			if missed, lost, three := d.start(); three.err != nil || len(missed)+len(lost) > 0 {
				t.Errorf("lane %s, %d checkpoints: gone %v, lost %v: %v", lane, passes, missed, lost, three)
			}
		}
	}
}
