package chunkstore

import (
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// DownCause is why a disk is marked down, which sets how long it must stay normal to rejoin; the disk record keeps its number.
type DownCause uint8

const (
	// DownSilent is no heartbeat for node_down_after or no answer to a probe; it rejoins at its next normal heartbeat.
	DownSilent DownCause = iota + 1
	// DownStalled is a stall, its oldest I/O past member_timeout but not node_down_after; it rejoins at its next normal heartbeat unless found failed then.
	DownStalled
	// DownAgain is a stall soon after its last flicker, DownLong one of node_down_after, DownLog a failed log, DownOtherLog another log found by a probe, DownFull a full log and DownSlow fail-slow. These are failures: the disk rejoins after a whole slow_disk_window normal, or at once while a PG it belongs to cannot serve without it.
	DownAgain
	DownLong
	DownLog
	DownOtherLog
	DownFull
	DownSlow
)

// waits reports whether w's wait is slow_disk_window normal rather than a normal heartbeat.
func (w *watched) waits() bool { return w.cause.failed() || w.inherited }

// failed reports whether c holds a disk down for slow_disk_window.
func (c DownCause) failed() bool { return c > DownStalled }

// flickers reports whether a down mark for c may count as a flicker, one the disk itself made, weighed at its next normal heartbeat.
func (c DownCause) flickers() bool { return c == DownStalled || c == DownLong || c == DownLog }

// Why is how a failure is named to an operator, "" for a cause that is none or fail-slow.
func (c DownCause) Why() string {
	switch c {
	case DownAgain:
		return FailedAgain
	case DownLong:
		return FailedLong
	case DownLog:
		return FailedLog
	case DownOtherLog:
		return FailedOtherLog
	case DownFull:
		return FailedFull
	}
	return ""
}

// MaxFlickers is how many of a disk's flickers the disk record keeps, so no flicker_limit passes it.
const MaxFlickers = 20

// Health is what the disk record keeps of the detector's view of a disk for the next leader: while down, its cause and whether
// flap damping holds it and whether its mark was weighed as a flicker; whether it is out of use for its flickers; and the last MaxFlickers of them, oldest first, as times on the leader's
// clock, which wrap for one before the node booted, or in a record as ages.
type Health struct {
	Cause                DownCause
	Damped, Weighed, Out bool
	Flickers             []core.Tick
}

// Health is disk id's Health, its flickers as times; the caller must not change them.
func (d *Detector) Health(id uint32) Health {
	w := d.watch(id)
	if w == nil {
		return Health{}
	}
	return Health{Cause: w.cause, Damped: w.damped, Weighed: w.down && (w.judged || w.counted), Out: w.out, Flickers: w.flickers}
}

// inherit takes a disk as the record has it from an earlier leader. One down for a stall or a failure, or damped, has its wait counted
// from its mark, whichever leader reads it, until it is seen unwell again; one down for silence, or no cause, waits for a heartbeat.
func (w *watched) inherit(r *RecordedDisk, now core.Tick) {
	w.flickers = r.Flickers
	for _, t := range w.flickers {
		if now-t <= FlapWindow {
			w.marks = append(w.marks, t)
		}
	}
	if !r.Up && !r.Weighed {
		w.marks = append(w.marks, r.DownSince)
	}
	w.marks = w.marks[max(0, len(w.marks)-FlapCount):]
	if r.Up {
		return
	}
	w.down, w.since, w.cause, w.damped, w.out = true, r.DownSince, max(r.Cause, DownSilent), r.Damped, r.Out
	w.inherited, w.silent = w.cause != DownSilent, w.cause == DownSilent
	w.normal, w.normalFrom = w.inherited || w.damped, w.since
	w.judged, w.counted = r.Weighed, r.Weighed
	switch {
	case w.cause == DownSlow:
		w.slowAt, w.slowSeen = w.since, true
	case w.cause.failed():
		w.failedAt, w.failedSeen, w.failedWhy = w.since, true, w.cause.Why()
	}
	if w.cause.flickers() {
		w.stallFrom, w.stalledAt, w.stalledSeen = w.since, w.since, true
		w.ioStalled = w.cause != DownLog
	}
}

// flicker counts w's down mark as one of its own making, once, and takes the disk out of use when that reaches its limit.
func (d *Detector) flicker(id uint32, w *watched, now core.Tick) {
	if w.counted {
		return
	}
	w.counted = true
	w.flickers = append(slices.Clone(w.flickers[max(0, len(w.flickers)+1-MaxFlickers):]), now)
	if f := d.Flicker(id, now); f.Limit > 0 && f.Count >= f.Limit && f.Kept == "" {
		// Out, it keeps those that took it out, whatever its pool's window and limit become.
		w.out, w.flickers = true, w.flickers[len(w.flickers)-f.Count:]
	}
}

// slowShare is the share, one in slowShare, of a disk's heartbeats over its slow time that find its own oldest I/O slow when the disk is what is slow.
const slowShare = 10

// ownSlowness reports whether w's own I/O was slow since slowFrom, not only its acknowledgments, which a slow link or a busy node delays as well.
// A heartbeat sees one moment of its second, so a slow disk under few writes may go unproven.
func (w *watched) ownSlowness(now core.Tick) bool {
	return w.slowIOs*slowShare >= int((now-w.slowFrom)/RetryAfter)
}

// Why a disk at its flicker limit stays in use.
const (
	// KeptMinLive: a PG it belongs to would go below min_live without it.
	KeptMinLive = "min_live"
	// KeptShared: more than half the disks of a pool it is in flicker, which is not one disk's fault.
	KeptShared = "pool"
)

// WarnFlickers is how many flickers within the window an operator is warned from.
const WarnFlickers = 3

// warnAt is how many flickers a disk is warned of from in a pool of this limit.
func warnAt(limit int) int { return min(WarnFlickers, max(limit, 1)) }

// FlickerState is how a disk stands against flicker_limit: its flickers within the window, or once out of use those that took it out,
// the limit, 0 for never, the window, whether it is out of use and since when, and, from the count it is warned of, why it would
// stay in use at its limit, "" for nothing that keeps it.
type FlickerState struct {
	Count, Limit int
	Window       core.Tick
	Out          bool
	OutSince     core.Tick
	Kept         string
}

// Flicker is disk id's FlickerState at now. A disk of several pools goes by the one that puts up with the most: a pool whose
// limit is 0, else the one with the most flickers left.
func (d *Detector) Flicker(id uint32, now core.Tick) FlickerState {
	w := d.watch(id)
	if w == nil {
		return FlickerState{}
	}
	var st FlickerState
	for i := range d.pools {
		if !d.pools[i].has(id) {
			continue
		}
		limit, window := d.pools[i].Pool.Flicker()
		if x := (FlickerState{Count: w.flickered(now, window), Limit: limit, Window: window}); st.Window == 0 || st.Limit != 0 && (limit == 0 || limit-x.Count > st.Limit-st.Count) {
			st = x
		}
	}
	st.Out = w.out
	if n := len(w.flickers); w.out && n > 0 {
		st.Count, st.OutSince = n, w.flickers[n-1]
	}
	if !st.Out && st.Count < warnAt(st.Limit) {
		return st
	}
	if stopped, _ := d.Held(id, now); stopped || !w.down && !d.keepsMinLive(id) {
		st.Kept = KeptMinLive
	} else if d.poolFlickers(id, now) {
		st.Kept = KeptShared
	}
	return st
}

// flickered counts w's flickers within window before now.
func (w *watched) flickered(now, window core.Tick) int {
	n := 0
	for _, t := range w.flickers {
		if now-t <= window {
			n++
		}
	}
	return n
}

// has reports whether disk id is one of p's.
func (p *PoolInputs) has(id uint32) bool {
	return slices.ContainsFunc(p.Disks, func(x Disk) bool { return x.ID == id })
}

// poolFlickers reports whether more than half the disks of a pool disk id is in, itself included, flickered WarnFlickers times or
// up to the pool's limit within its window, or are out.
func (d *Detector) poolFlickers(id uint32, now core.Tick) bool {
	for i := range d.pools {
		p := &d.pools[i]
		if !p.has(id) {
			continue
		}
		limit, window := p.Pool.Flicker()
		n := 0
		for _, x := range p.Disks {
			if o := d.watch(x.ID); o != nil && (o.out || o.flickered(now, window) >= warnAt(limit)) {
				n++
			}
		}
		if 2*n > len(p.Disks) {
			return true
		}
	}
	return false
}

// TakeBack forgets disk id's flickers at an operator's word and ends its time out of use: it rejoins at its next normal heartbeat.
// A disk not out that is down for its last stall, failure or flap damping waits on as it did.
func (d *Detector) TakeBack(id uint32) {
	w := d.watch(id)
	if w == nil {
		return
	}
	if w.out {
		w.out, w.damped, w.inherited, w.cause, w.marks = false, false, false, DownSilent, nil
	}
	w.flickers = nil
	d.changes++
}
