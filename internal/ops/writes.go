package ops

import (
	"fmt"
	"strings"
	"time"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
)

// StuckWrite is how long a primary's oldest client write may go unanswered before status names
// its PG: five member timeouts, past which a silent member should long have been marked down.
const StuckWrite = 5 * chunkstore.MemberTimeoutAfter

// PGWrites is a PG primary's client writes and punches it has not answered, the oldest's age,
// whether the primary holds it and the disks it waits on, as Member has them; zero when no primary
// was read.
type PGWrites struct {
	InFlight    uint32    `json:"in_flight"`
	OldestAgeUs core.Tick `json:"oldest_age_us"`
	Held        bool      `json:"oldest_held,omitempty"`
	Waits       []uint32  `json:"oldest_waits"`
}

// IsZero reports whether no write is in flight, for status -o json to leave w out.
func (w PGWrites) IsZero() bool { return w.InFlight == 0 }

func (v *view) writes(pool, pg, interval uint32) PGWrites {
	if m := v.primary(pool, pg, interval); m != nil {
		return PGWrites{InFlight: m.Writes, OldestAgeUs: m.OldestWriteAgeUs, Held: m.OldestWriteHeld, Waits: m.OldestWriteWaits}
	}
	return PGWrites{}
}

// stuckWrites names the PGs whose primary's oldest client write is older than StuckWrite, the
// oldest of them first.
func (st *Status) stuckWrites() {
	var stuck []*PGStatus
	for i := range st.PGs {
		if p := &st.PGs[i]; p.Writes.InFlight > 0 && p.Writes.OldestAgeUs >= StuckWrite {
			stuck = append(stuck, p)
		}
	}
	if len(stuck) == 0 {
		return
	}
	first := stuck[0]
	for _, p := range stuck {
		if p.Writes.OldestAgeUs > first.Writes.OldestAgeUs {
			first = p
		}
	}
	name := fmt.Sprintf("%d.%d", first.Pool, first.PG)
	text := fmt.Sprintf("%s with a client write unanswered past %s; PG %s's %s", count(len(stuck), "PG"), us(StuckWrite), name, st.writesText(&first.Writes))
	st.Now = append(st.Now, item("write_stuck", text, "rock-solid explain pg "+name))
}

// writesText is w as explain pg prints it.
func (st *Status) writesText(w *PGWrites) string {
	s := fmt.Sprintf("%d in flight on the primary, the oldest %s old", w.InFlight, us(w.OldestAgeUs).Round(100*time.Millisecond))
	switch {
	case w.Held:
		return s + ", held by the primary until its PG peers, its chunk recovers or a new interval"
	case len(w.Waits) == 0:
		return s + ", not yet ordered by the primary's store"
	}
	var on []string
	for _, d := range w.Waits {
		on = append(on, st.diskName(d))
	}
	return s + ", waiting on " + strings.Join(on, ", ")
}

// diskName is disk d with its node, as the cluster map places it.
func (st *Status) diskName(d uint32) string {
	for _, k := range st.Disks {
		if k.Disk == d && k.Node != 0 {
			return fmt.Sprintf("disk %d (%s)", d, NodeName(k.Node))
		}
	}
	return fmt.Sprintf("disk %d", d)
}
