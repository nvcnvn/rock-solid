package chunkstore

import (
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// orderParts is how many entries of blocks orderLog's write has, after the one that names its writer.
const orderParts = 3

// orderLog is a disk's log past its replay point, as far as one undecided write goes: which of the write's entries each record
// holds, as bits, whether the record rotted, and where the store last logged each entry.
type orderLog struct {
	n    int
	recs [orderLogMax]orderRec
	at   [orderParts + 1]int
}

type orderRec struct {
	holds uint8
	lost  bool
}

const orderLogMax = 6

// again logs the oldest entry again, as Store.relogHeld does, or a record of another chunk.
func (l orderLog) again(other bool) orderLog {
	if !other {
		k := slices.Index(l.at[:], slices.Min(l.at[:]))
		l.recs[l.n].holds, l.at[k] = 1<<k, l.n
	}
	l.n++
	return l
}

// checkpoint has the replay start k records later.
func (l orderLog) checkpoint(k int) orderLog {
	n := orderLog{n: l.n - k}
	copy(n.recs[:], l.recs[k:l.n])
	for i := range l.at {
		n.at[i] = l.at[i] - k
	}
	return n
}

// restart replays the log: it returns the log with each entry where replay last found it, -1 for nowhere, and whether an entry of the
// write lies past the first lost record.
func (l orderLog) restart() (n orderLog, after bool) {
	n = l
	lost := false
	for i := range n.at {
		n.at[i] = -1
	}
	for i, r := range l.recs[:l.n] {
		if r.lost {
			lost = true
			continue
		}
		for k := range n.at {
			if r.holds&(1<<k) != 0 {
				n.at[k], after = i, after || lost
			}
		}
	}
	return n, after
}

// An undecided write's entries are logged again oldest first, records of it and of other chunks rot, up to two at a time, checkpoints
// pass records, and the disk restarts, in every order that fits a log of a few records and as often as it takes to meet no new
// one. The first record holds the writer's entry and one or more parts. No restart past a lost record passes for whole a write
// whose first parts are gone, for a write that starts the chunk and for one that starts later.
func TestNoOrderOfLoggingAgainHidesTheLostStartOfAWrite(t *testing.T) {
	t.Parallel()
	for _, start := range []uint16{0, 8} {
		var s Store
		passes := func(l *orderLog, after bool) bool {
			s.held = s.held[:0]
			var w []int32
			for k, i := range l.at {
				if i < 0 {
					continue
				}
				e := disklog.Entry{Kind: disklog.EntryWrite, First: start + uint16(k-1), Count: 1, Last: k == orderParts}
				if k == 0 {
					e = disklog.Entry{Kind: disklog.EntryWriter}
				}
				w = append(w, int32(len(s.held)))
				s.held = append(s.held, item{entry: e, lsn: uint64(i + 1)})
			}
			if len(w) == 0 {
				return false
			}
			ok, ended := s.unbrokenWrite(w, after)
			return ok && ended
		}
		seen, proven := map[orderLog]string{}, 0
		var next []orderLog
		visit := func(l orderLog, how string) {
			if _, ok := seen[l]; !ok {
				seen[l] = how
				next = append(next, l)
			}
		}
		for shared := 1; shared <= orderParts; shared++ {
			l := orderLog{n: 1}
			for k := range l.at {
				if k > shared {
					l.n++
				}
				l.recs[l.n-1].holds |= 1 << k
				l.at[k] = l.n - 1
			}
			visit(l, fmt.Sprintf("the writer and %d parts share a record", shared))
		}
		for len(next) > 0 {
			l := next[len(next)-1]
			next = next[:len(next)-1]
			how := seen[l]
			if l.n < orderLogMax {
				visit(l.again(false), how+"; again")
				visit(l.again(true), how+"; another chunk's")
			}
			for k := 1; k <= slices.Min(l.at[:]); k++ {
				visit(l.checkpoint(k), fmt.Sprintf("%s; checkpoint past %d", how, k))
			}
			for i := range l.n {
				for j := i; j < l.n; j++ {
					rot := l
					rot.recs[i].lost, rot.recs[j].lost = true, true
					n, after := rot.restart()
					if !passes(&n, after) {
						continue
					}
					how := fmt.Sprintf("%s; lose %d and %d, restart", how, i, j)
					if slices.Contains(n.at[:], -1) {
						t.Fatalf("the disk passes for whole a write from block %d with entries at %v: %s", start, n.at, how)
					}
					proven++
					visit(n, how)
				}
			}
		}
		if proven == 0 {
			t.Errorf("from block %d no restart past a lost record passed a write for whole, so nothing was checked", start)
		}
		t.Logf("from block %d: %d logs, %d restarts that passed the write for whole", start, len(seen), proven)
	}
}
