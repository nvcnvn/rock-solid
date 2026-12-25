package node

import (
	"encoding/binary"
	"os"
)

var holePlant = os.Getenv("SWARM_HOLE")

// plantHole zeroes in data, what a holder of the lock read, one record that has a later one behind it, as a real loss would: the
// first of the kind SWARM_HOLE names.
func (w *swarmRun) plantHole(from int, data []byte, own uint64) {
	if holePlant == "" {
		return
	}
	if w.holePlanted {
		for i := 0; (i+1)*swarmRec <= len(data); i++ {
			if binary.LittleEndian.Uint64(data[i*swarmRec:]) == w.holeID {
				clear(data[i*swarmRec : (i+1)*swarmRec])
			}
		}
		return
	}
	lg := &w.log
	last := len(data)/swarmRec - 1
	for i := 0; i < last; i++ {
		id := binary.LittleEndian.Uint64(data[i*swarmRec:])
		if id == 0 || id == own {
			continue
		}
		kind := "done"
		for _, r := range lg.pend {
			if r.id != id {
				continue
			}
			told := r.m.lost[r.fh] || r.m.left(r.granted)
			switch {
			case r.certain:
				kind = "certain"
			case r.failed && !told:
				kind = "failed-only"
			case !r.lost():
				kind = "untold"
			default:
				kind = "lost"
			}
		}
		w.holeKinds[kind]++
		if kind == holePlant {
			clear(data[i*swarmRec : (i+1)*swarmRec])
			w.holePlanted, w.holeID = true, id
			w.mounts[0].tb.Logf("planted: %s record %#x of %v zeroed at %d, calls failed since its append %v", kind, id, lg.pend, w.s.Time(), w.holeWhy[id])
			return
		}
	}
}
