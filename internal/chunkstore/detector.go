package chunkstore

import (
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lease"
)

// NodeDownAfter is node_down_after: how long the control plane waits for a disk's heartbeat before it marks the disk down.
const NodeDownAfter = core.Tick(5_000_000)

// SlowDiskFactor is slow_disk_factor: how many times its pool's median a disk's acknowledgment latency must reach to count as slow.
const SlowDiskFactor = 10

// SlowDiskWindow is slow_disk_window: how long a disk must stay slow before it is marked down, and stay normal before a disk marked down as slow or failed rejoins.
const SlowDiskWindow = core.Tick(60_000_000)

// FlapCount is flap_count: the marks within FlapWindow that hold a disk down.
const FlapCount = 5

// FlapWindow is flap_window: the window FlapCount marks are counted in, and how long a disk they hold down must stay normal to rejoin.
const FlapWindow = core.Tick(600_000_000)

// DetectTimer is the timer on which the detector marks down the disks whose heartbeats or probe answers are late.
const DetectTimer core.TimerID = 0x64746374

// latencyFresh is how recent the other disks' latencies must be to judge a disk against them: two heartbeats.
const latencyFresh = 2 * RetryAfter

// watched is the detector's view of one disk.
type watched struct {
	addr  core.NodeID
	known bool
	// quiet is set for a disk not heard from whose node Quiet named, until Spoke: no grace covers it; quietRaw is heard on the raw clock.
	quiet    bool
	quietRaw core.Tick
	heard    core.Tick
	down     bool
	since    core.Tick
	cause    DownCause
	// inherited is set for a disk the record had down for a stall or a failure until it is up: even a first stall waits slow_disk_window then.
	inherited bool
	// silent is set once it was not heard from for node_down_after since it last went down, as a probe unanswered for member_timeout does not show.
	silent bool
	// out holds the disk down for its flickers until an operator takes it back; counted is set once its last down mark was weighed as one.
	out, counted bool
	flickers     []core.Tick
	// needed is set while its normal heartbeats find a PG that cannot serve without it, since neededFrom.
	needed     bool
	neededFrom core.Tick
	// damped holds the disk down until a whole flap_window passes normal; marks are its last FlapCount marks, oldest first.
	damped bool
	marks  []core.Tick
	// normal is set while its heartbeats have been normal since normalFrom; slow while its latency has been slow since slowFrom.
	normal     bool
	normalFrom core.Tick
	slow       bool
	slowFrom   core.Tick
	// slowIOs is how many of its heartbeats since slowFrom found its own oldest I/O as slow.
	slowIOs int
	lat     core.Tick
	latAt   core.Tick
	probe   core.RequestID
	probeAt core.Tick
	// stalledAt, failedAt and slowAt are when it was last found stalled, failed and judged slow, valid once stalledSeen, failedSeen or slowSeen;
	// failedWhy says why it was found failed, stallFrom when its last stall began and stallIO the age of its oldest I/O at stalledAt.
	stalledAt, failedAt, slowAt       core.Tick
	stalledSeen, failedSeen, slowSeen bool
	failedWhy                         string
	stallFrom, stallIO                core.Tick
	// judged is set once its last stall was weighed against its pool, ioStalled once an I/O of it was late, as a log that failed at once shows none.
	judged, ioStalled bool
	// full is set while its heartbeats say its log is full.
	full bool
}

// Detector is the control-plane leader's failure detection: it marks a disk down when its heartbeats stop for node_down_after, when its oldest unfinished I/O passes member_timeout or its log fails or is full, holding a full disk down while it stays full, when a probe sent on a primary's member_timeout report finds it so or goes unanswered for member_timeout, all at once, and when its acknowledgment latency stays above slow_disk_factor times its pool's median for slow_disk_window unless a PG would drop below min_live; it marks it up once it has been normal long enough, holding a flapping disk down, and taking one that keeps flickering out of use.
type Detector struct {
	rec      *DiskRecord
	disks    []watched
	table    *Table
	pools    []PoolInputs
	probes   *uint64
	last     core.Tick
	timerAt  core.Tick
	grace    *Grace
	raw      core.Tick
	doubt    *Doubt
	changes  uint64
	slowKept []uint32
	rep      Report
	// noFullFail plants a detector that takes a heartbeat saying full as normal.
	noFullFail bool
	// normalAnew plants a detector that starts slow_disk_window anew at every heartbeat.
	normalAnew bool
	undecoded  Undecoded
}

// Undecoded counts the frames the detector dropped because they did not decode.
func (d *Detector) Undecoded() *Undecoded { return &d.undecoded }

// NewDetector watches the disks of rec from start, the beginning of this leader's lease: a disk not heard from by start plus node_down_after is marked down then, and a disk rec has down stays down from when rec says, for the cause rec says. It numbers its probes above *probes, the last probe ID sent from its address, and keeps *probes the last it sent: a probe answer matches by ID alone, so a late one to an earlier detector's probe must name none of this one's.
func NewDetector(rec *DiskRecord, start core.Tick, probes *uint64) *Detector {
	d := &Detector{rec: rec, last: start, probes: probes, doubt: &Doubt{}}
	d.sync(start)
	return d
}

// PlantNormalAnew plants a detector that starts the wait for normal heartbeats anew at each one, for the runs of other packages.
func (d *Detector) PlantNormalAnew() { d.normalAnew = true }

// Grace is how long a new control-plane leader, which its nodes may reach only late, waits for a
// disk it has not heard from: until its boot clock passes Boot and its raw clock Raw. A zero Raw
// is set at the detector's next event to that event's raw reading plus what Boot has left.
type Grace struct{ Boot, Raw core.Tick }

// Await marks no disk the detector has not yet heard from down as silent within g, except on a primary's member_timeout report naming it or once Quiet named it; g outlives the detector, for the next one of the same lease.
func (d *Detector) Await(g *Grace) { d.grace = g }

// Quiet counts disk id, which the detector has not heard from, silent since heard, when its node last spoke to this leader
// as a follower, and marks it down once both clocks show node_down_after since, whatever the grace, unless Spoke says its node
// spoke again.
func (d *Detector) Quiet(id uint32, heard lease.Time) {
	if w := d.watch(id); w != nil && !w.known {
		w.quiet, w.heard, w.quietRaw = true, heard.Boot, heard.Raw
	}
}

// Spoke has the grace cover disk id again: its node runs, though the disk's own heartbeats may still go to the old leader.
func (d *Detector) Spoke(id uint32, now core.Tick) {
	if w := d.watch(id); w != nil && w.quiet && !w.known {
		w.quiet, w.heard = false, now
		d.doubt.spoke(id)
	}
}

// DoubtMost is how long in all a leader in touch hears nothing of a disk before no cut of its own keeps the disk up: twice what
// a live node may take to be heard after one.
const DoubtMost = core.Tick(17_000_000)

// Doubt is how a leader that was cut off itself, and so cannot tell who fell silent, waits before it takes silence for death.
type Doubt struct {
	// Until is the wait after the latest cut.
	Until Grace
	// touch is how long in all the leader was in touch, words what it was at each disk's last word.
	touch core.Tick
	words []core.Tick
}

// InTouch adds by, on the slower of the leader's clocks, to how long it was in touch.
func (b *Doubt) InTouch(by core.Tick) { b.touch += by }

func (b *Doubt) spoke(id uint32) { b.words[id-1] = b.touch }

// silent is how long in all the leader was in touch and heard nothing of disk id.
func (b *Doubt) silent(id uint32) core.Tick { return b.touch - b.words[id-1] }

// Doubt marks no disk down for a silence of node_down_after within b.Until, or until the leader was in touch for DoubtMost in all
// since its last word; a probe unanswered for member_timeout, which a live primary asked for, marks its disk all the same. b
// outlives the detector, for the next one of the same lease.
func (d *Detector) Doubt(b *Doubt) {
	d.doubt = b
	d.sync(d.last)
}

// Doubted reports whether disk id is up only as Doubt says so.
func (d *Detector) Doubted(id uint32, now core.Tick) bool {
	w := d.watch(id)
	if w == nil || w.down || !w.known && !w.quiet && now < d.graceEnd(now) || now >= d.doubt.Until.end(now, d.raw) {
		return false
	}
	// A stop gives a silent disk a heartbeat more (wake), which is no word from it.
	return now-min(w.heard, now) >= NodeDownAfter || d.doubt.silent(id) >= NodeDownAfter
}

// end is when g ends on the boot clock, as that reads now and the raw one raw.
func (g Grace) end(now, raw core.Tick) core.Tick {
	if raw < g.Raw {
		return max(g.Boot, now+g.Raw-raw)
	}
	return g.Boot
}

// graceEnd is when, on the boot clock as it reads now, the grace ends: at once outside one.
func (d *Detector) graceEnd(now core.Tick) core.Tick {
	if d.grace == nil {
		return 0
	}
	return d.grace.end(now, d.raw)
}

// View gives the detector the table and pool inputs its min_live rules read.
func (d *Detector) View(t *Table, pools []PoolInputs) { d.table, d.pools = t, pools }

// Mark is the live mark of disk id and, when down, since when.
func (d *Detector) Mark(id uint32) (Mark, core.Tick) {
	if w := d.watch(id); w != nil && w.down {
		return MarkDown, w.since
	}
	return MarkUp, 0
}

// Silent reports whether disk id is down and was not heard from for node_down_after since it went down, by this detector or, for a disk recorded down as silent, an earlier leader's.
func (d *Detector) Silent(id uint32) bool {
	w := d.watch(id)
	return w != nil && w.down && w.silent
}

// SetDownSince counts disk id, held down, as down since since, the count placement reads.
func (d *Detector) SetDownSince(id uint32, since core.Tick) {
	if w := d.watch(id); w != nil && w.down {
		w.since = since
	}
}

// Heard is when disk id was last heard from and its marks within its last FlapCount, false for a disk the detector does not watch.
func (d *Detector) Heard(id uint32) (core.Tick, int, bool) {
	if w := d.watch(id); w != nil {
		return w.heard, len(w.marks), true
	}
	return 0, 0, false
}

// Known reports whether disk id's node has reported it to this detector, whose grace covers it until then.
func (d *Detector) Known(id uint32) bool {
	w := d.watch(id)
	return w != nil && w.known
}

// DownState is why a down disk is held down and what its rejoin waits on: Failed for a repeated or
// long stall, one an earlier leader marked, a failed log, fail-slow or a full log, which wait SlowDiskWindow normal, against silence
// and Stalled, a first short stall, which wait for the next normal heartbeat; Full while its heartbeats say its log is full, which holds it down;
// Out for its flickers, which waits for an operator; Damped for the flap damping, which waits FlapWindow; and Normal,
// since NormalFrom (0 until then), once its heartbeats are normal, which both waits count from.
type DownState struct {
	Failed, Stalled, Full, Out, Damped, Normal bool
	NormalFrom                                 core.Tick
}

// Down is disk id's DownState, false for a disk the detector does not hold down.
func (d *Detector) Down(id uint32) (DownState, bool) {
	w := d.watch(id)
	if w == nil || !w.down {
		return DownState{}, false
	}
	st := DownState{Failed: w.waits(), Stalled: w.cause == DownStalled && !w.inherited, Full: w.full, Out: w.out, Damped: w.damped, Normal: w.normal && w.known}
	if st.Normal {
		st.NormalFrom = w.normalFrom
	}
	return st, true
}

// Why a disk was found failed.
const (
	FailedAgain    = "stalled twice, not with its pool"
	FailedLong     = "stalled for node_down_after"
	FailedLog      = "its log failed"
	FailedFull     = "its log is full"
	FailedOtherLog = "a probe found another log on it"
)

// Marked reports whether disk id was found failed, and judged slow, within FlapWindow before now.
func (d *Detector) Marked(id uint32, now core.Tick) (failed, slow bool) {
	st := d.Stalls(id, now)
	return st.Failed != "", st.Slow
}

// Stall is what the detector found of a disk's stalls and slowness within FlapWindow: why it was found failed, "" if
// it was not, whether it was stalled and judged slow, and its last stall's time and its oldest I/O's age then.
type Stall struct {
	Failed        string
	Stalled, Slow bool
	At, IO        core.Tick
}

// Stalls is disk id's Stall at now; At and IO hold its last stall at any age.
func (d *Detector) Stalls(id uint32, now core.Tick) Stall {
	w := d.watch(id)
	if w == nil {
		return Stall{}
	}
	st := Stall{Stalled: w.stalledSeen && now-w.stalledAt <= FlapWindow, Slow: w.slowSeen && now-w.slowAt <= FlapWindow}
	if w.failedSeen && now-w.failedAt <= FlapWindow {
		st.Failed = w.failedWhy
	}
	if w.stalledSeen {
		st.At, st.IO = w.stalledAt, w.stallIO
	}
	return st
}

// Changes counts the marks the detector has changed.
func (d *Detector) Changes() uint64 { return d.changes }

// Slow lists the disks slow for slow_disk_window that stay up because marking them down would leave a PG below min_live; the pool reports them, and the caller must not change it.
func (d *Detector) Slow() []uint32 { return d.slowKept }

// sync watches every disk the record gained, heard from at now, down since the record's time if the record has it down.
func (d *Detector) sync(now core.Tick) {
	for len(d.disks) < len(d.rec.Disks()) {
		w := watched{heard: now}
		w.inherit(&d.rec.Disks()[len(d.disks)], now)
		d.disks = append(d.disks, w)
	}
	for len(d.doubt.words) < len(d.disks) {
		d.doubt.words = append(d.doubt.words, d.doubt.touch)
	}
}

// watch is disk id's view, nil if the record does not know it or its log is gone.
func (d *Detector) watch(id uint32) *watched {
	if id == 0 || int(id) > len(d.disks) || d.rec.Disks()[id-1].Gone {
		return nil
	}
	return &d.disks[id-1]
}

func (d *Detector) byLog(log uint64) (uint32, *watched) {
	i := slices.IndexFunc(d.rec.Disks(), func(r RecordedDisk) bool { return r.Log == log })
	if i < 0 {
		return 0, nil
	}
	return uint32(i + 1), d.watch(uint32(i + 1))
}

// OnEvent takes a disk's heartbeat, a primary's member_timeout report, a probe's answer, DetectTimer or Resumed, sends probes and arms DetectTimer for the next deadline.
func (d *Detector) OnEvent(ctx *core.Context, ev *core.Event, out []core.Action) []core.Action {
	d.sync(ctx.Now)
	d.raw = ctx.Raw
	if g := d.grace; g != nil && g.Raw == 0 {
		g.Raw = ctx.Raw + g.Boot - min(g.Boot, ctx.Now)
	}
	if ev.Kind == core.EvResumed || ctx.Now-d.last > latencyFresh {
		d.wake(ctx.Now)
	}
	d.last = ctx.Now
	switch ev.Kind {
	case core.EvNetRecv:
		out = d.recv(ctx, ev, out)
	case core.EvTimer:
		if ev.Timer == DetectTimer {
			d.timerAt = 0
		}
	}
	return d.check(ctx.Now, out)
}

func (d *Detector) recv(ctx *core.Context, ev *core.Event, out []core.Action) []core.Action {
	frame, data := Frame(ctx.Pool, &ev.Msg)
	defer freeBuf(ctx, ev.Msg.Buf)
	kind, err := Peek(frame)
	if !d.undecoded.OK(kind, err) {
		return out
	}
	switch kind {
	case KindReport:
		if d.undecoded.OK(kind, DecodeReport(frame, data, &d.rep)) {
			d.report(ctx.Now, ev.Peer, &d.rep)
		}
	case KindMemberTimeout:
		var mt MemberTimeout
		if d.undecoded.OK(kind, DecodeMemberTimeout(frame, data, &mt)) {
			out = d.timedOut(ctx.Now, &mt, out)
		}
	case KindProbeReply:
		var pr ProbeReply
		if d.undecoded.OK(kind, DecodeProbeReply(frame, data, &pr)) {
			d.probed(ctx.Now, &pr)
		}
	}
	return out
}

// wake gives every disk at least one more heartbeat before it counts as silent, and every probe out a whole member_timeout, once the detector may have stood still: on Resumed, or when its last event is more than two heartbeats old, which, while any loop heartbeats each second, only a stop of its own node makes it.
func (d *Detector) wake(now core.Tick) {
	for i := range d.disks {
		w := &d.disks[i]
		w.heard = max(w.heard, now-NodeDownAfter+RetryAfter)
		if w.probe != 0 {
			w.probeAt = now
		}
	}
}

// report takes a heartbeat from the loop at peer: each disk it names is heard from, marked down if stalled, failed or full, even below min_live, and judged for rejoining; each member latency it carries is judged against the pool.
// A full disk stays down while its heartbeats say full: peered in again it would fail the decision's persist.
func (d *Detector) report(now core.Tick, peer core.NodeID, rp *Report) {
	for _, s := range rp.Disks {
		id, w := d.byLog(s.Log)
		if w == nil {
			continue
		}
		w.heard, w.addr, w.known = now, peer, true
		d.doubt.spoke(id)
		w.full = s.Full && !d.noFullFail
		if s.Failed || s.Oldest >= MemberTimeoutAfter || w.full {
			cause := DownStalled
			switch {
			case s.Failed:
				cause = DownLog
			case w.full:
				cause = DownFull
			}
			d.stalled(id, w, now, s.Oldest, cause)
			continue
		}
		if !w.normal {
			w.normal, w.normalFrom = true, now
		}
		if w.slow && d.slower(id, s.Oldest, now) {
			w.slowIOs++
		}
		d.rejoin(id, w, now)
	}
	for _, l := range rp.Latencies {
		if w := d.watch(l.Disk); w != nil {
			if now-w.latAt > latencyFresh {
				w.slow = false
				d.slowKept = slices.DeleteFunc(d.slowKept, func(x uint32) bool { return x == l.Disk })
			}
			w.lat, w.latAt = l.Latency, now
			d.judge(l.Disk, w, now)
		}
	}
}

// timedOut probes the disk a primary waited on past member_timeout, unless it is down, a probe of it is out or no heartbeat gave its loop's address yet, which its first heartbeat, due within a second, then stands for.
func (d *Detector) timedOut(now core.Tick, mt *MemberTimeout, out []core.Action) []core.Action {
	w := d.watch(mt.Disk)
	if w != nil && !w.known && !w.down && now < d.graceEnd(now) {
		// No probe can reach a disk never heard from; a live node waiting on the old leader still answers its PGs' primaries.
		w.normal = false
		d.markDown(mt.Disk, w, now, DownSilent)
	}
	if w == nil || w.down || w.probe != 0 || !w.known {
		return out
	}
	*d.probes++
	w.probe, w.probeAt = core.RequestID(*d.probes), now
	a := core.Action{Kind: core.ActNetSend, Peer: w.addr}
	a.Msg.Len = uint16(copy(a.Msg.Body[:], AppendProbe(nil, &Probe{ID: w.probe, Disk: mt.Disk})))
	return append(out, a)
}

// probed takes a probe's answer: a disk stalled, failed or holding another log is marked down at once.
func (d *Detector) probed(now core.Tick, pr *ProbeReply) {
	for i := range d.disks {
		id := uint32(i + 1)
		w := d.watch(id)
		if w == nil || w.probe != pr.ID || pr.ID == 0 {
			continue
		}
		w.probe = 0
		switch {
		case pr.Failed:
			d.stalled(id, w, now, pr.Oldest, DownLog)
		case pr.Log != d.rec.Disks()[i].Log:
			d.stalled(id, w, now, pr.Oldest, DownOtherLog)
		case pr.Oldest >= MemberTimeoutAfter:
			d.stalled(id, w, now, pr.Oldest, DownStalled)
		}
		return
	}
}

// stalled marks disk id down at once for cause, found with its oldest I/O age old. At member_timeout a slow
// disk's one long I/O and a hung disk look alike, so a stall younger than node_down_after, by its I/O's age and by
// how long its heartbeats have shown it, is only stalled until rejoin weighs it.
func (d *Detector) stalled(id uint32, w *watched, now, age core.Tick, cause DownCause) {
	if !(w.down && w.cause.flickers() && !w.normal) {
		w.stallFrom, w.judged, w.ioStalled = now, false, false
	}
	w.normal = false
	w.stalledAt, w.stalledSeen, w.stallIO, w.ioStalled = now, true, age, w.ioStalled || age >= MemberTimeoutAfter
	if cause == DownStalled && (age >= NodeDownAfter || now-w.stallFrom >= NodeDownAfter) {
		cause = DownLong
	}
	if cause.failed() {
		w.failedAt, w.failedSeen, w.failedWhy = now, true, cause.Why()
	}
	d.markDown(id, w, now, cause)
}

// weigh judges a stalled disk, or one whose log failed, at its first normal heartbeat: a stall more than half the other
// disks of a pool it is in shared is the pool's load, and one they did not is a flicker, which within flap_window of the
// last finds a disk failed that had only stalled.
func (d *Detector) weigh(id uint32, w *watched, now core.Tick) {
	w.judged = true
	if d.shared(id, w) {
		return
	}
	if n := len(w.flickers); w.cause == DownStalled && n > 0 && w.stallFrom <= w.flickers[n-1]+FlapWindow {
		w.cause = DownAgain
		w.failedAt, w.failedSeen, w.failedWhy = now, true, FailedAgain
	}
	d.flicker(id, w, now)
}

// shared reports whether more than half the other disks of some pool w's disk is in, those down as silent left out,
// stalled within a heartbeat of its last stall, as fail-slow judges latency against the pool's median.
func (d *Detector) shared(id uint32, w *watched) bool {
	for _, p := range d.pools {
		if !slices.ContainsFunc(p.Disks, func(x Disk) bool { return x.ID == id }) {
			continue
		}
		n, k := 0, 0
		for _, x := range p.Disks {
			o := d.watch(x.ID)
			if x.ID == id || o == nil || o.down && o.cause == DownSilent {
				continue
			}
			n++
			if o.stalledSeen && o.ioStalled && o.stalledAt+RetryAfter >= w.stallFrom && o.stallFrom <= w.stalledAt+RetryAfter {
				k++
			}
		}
		if 2*k > n {
			return true
		}
	}
	return false
}

// check marks down as silent every disk not heard from for node_down_after or whose probe went unanswered for member_timeout, and arms DetectTimer for the next such deadline.
func (d *Detector) check(now core.Tick, out []core.Action) []core.Action {
	next, doubt := core.Tick(0), d.doubt.Until.end(now, d.raw)
	soonest := func(t core.Tick) {
		if next == 0 || t < next {
			next = t
		}
	}
	for i := range d.disks {
		id := uint32(i + 1)
		w := d.watch(id)
		if w == nil {
			continue
		}
		if w.probe != 0 {
			if now-w.probeAt >= MemberTimeoutAfter {
				w.probe = 0
				w.normal = false
				d.markDown(id, w, now, DownSilent)
			} else {
				soonest(w.probeAt + MemberTimeoutAfter)
			}
		}
		due := max(w.heard+NodeDownAfter, doubt)
		if d.doubt.silent(id) >= DoubtMost {
			due = 0
		}
		switch {
		case w.known:
		case w.quiet:
			due = max(due, now+w.quietRaw+NodeDownAfter-min(d.raw, w.quietRaw+NodeDownAfter))
		default:
			due = max(due, d.graceEnd(now))
		}
		if now >= due {
			w.normal = false
			d.markDown(id, w, now, DownSilent)
			w.silent = true
		} else if !w.down {
			soonest(due)
		}
	}
	if next != 0 && (d.timerAt == 0 || next < d.timerAt) {
		d.timerAt = next
		out = append(out, core.Action{Kind: core.ActSetTimer, Timer: DetectTimer, At: next})
	}
	return out
}

// markDown marks disk id down for cause at now, holding it down if this is its FlapCount-th mark within FlapWindow; a disk already down keeps its since and takes the longer cause.
func (d *Detector) markDown(id uint32, w *watched, now core.Tick, cause DownCause) {
	if cause == DownSilent {
		w.full = false
	}
	if w.down {
		if cause.failed() || !w.cause.failed() {
			w.cause = max(cause, min(w.cause, DownStalled))
		}
		return
	}
	w.down, w.since, w.cause, w.slow, w.normal, w.probe, w.counted, w.judged, w.silent = true, now, cause, false, false, 0, false, false, false
	if len(w.marks) == FlapCount {
		w.marks = w.marks[1:]
	}
	w.marks = append(w.marks, now)
	if len(w.marks) == FlapCount && now-w.marks[0] <= FlapWindow {
		w.damped = true
	}
	d.slowKept = slices.DeleteFunc(d.slowKept, func(x uint32) bool { return x == id })
	d.rec.Down(id, now)
	d.changes++
}

// rejoin marks a down disk up once it has been normal for its cause's wait, or for flap_window if damped. A PG it belongs to that cannot serve without it lifts the wait, and the damping too when placement would not refill the disk's member there. A disk out of use stays so but for such a PG.
func (d *Detector) rejoin(id uint32, w *watched, now core.Tick) {
	if !w.down || !w.normal {
		return
	}
	if w.cause.flickers() && !w.judged {
		d.weigh(id, w, now)
	}
	if d.normalAnew && w.waits() {
		w.normalFrom = now
	}
	stopped, unrefilled := d.Held(id, now)
	if !stopped || !w.needed {
		w.needed, w.neededFrom = stopped, now
	}
	// Needed for node_down_after while normal, the PG's other members had time to come back too, as after a restart of its node or of the whole cluster.
	if w.out && (!stopped || now-max(w.normalFrom, w.neededFrom) < NodeDownAfter) || w.damped && now-w.normalFrom < FlapWindow && !unrefilled {
		return
	}
	if w.waits() && now-w.normalFrom < SlowDiskWindow && !stopped {
		return
	}
	w.down, w.out, w.damped, w.inherited, w.cause = false, false, false, false, 0
	d.rec.Up(id)
	d.changes++
}

// judge marks an up disk down once its latency has stayed above SlowDiskFactor times the median of its pool's other disks for SlowDiskWindow, unless that would leave a PG below min_live.
func (d *Detector) judge(id uint32, w *watched, now core.Tick) {
	if w.down {
		return
	}
	if !d.slower(id, w.lat, now) {
		w.slow = false
		d.slowKept = slices.DeleteFunc(d.slowKept, func(x uint32) bool { return x == id })
		return
	}
	if !w.slow {
		w.slow, w.slowFrom, w.slowIOs = true, now, 0
	}
	if now-w.slowFrom < SlowDiskWindow {
		return
	}
	w.slowAt, w.slowSeen = now, true
	if d.keepsMinLive(id) {
		d.markDown(id, w, now, DownSlow)
		if w.ownSlowness(now) {
			d.flicker(id, w, now)
		}
	} else if !slices.Contains(d.slowKept, id) {
		d.slowKept = append(d.slowKept, id)
	}
}

// slower reports whether took, a latency of disk id or the age of an I/O of its own, is above SlowDiskFactor times the lower median of the fresh latencies of the other up disks of some pool it is in.
func (d *Detector) slower(id uint32, took, now core.Tick) bool {
	var lats []core.Tick
	for _, p := range d.pools {
		if !slices.ContainsFunc(p.Disks, func(x Disk) bool { return x.ID == id }) {
			continue
		}
		lats = lats[:0]
		for _, x := range p.Disks {
			if o := d.watch(x.ID); x.ID != id && o != nil && !o.down && o.latAt != 0 && now-o.latAt <= latencyFresh {
				lats = append(lats, o.lat)
			}
		}
		if len(lats) == 0 {
			continue
		}
		slices.Sort(lats)
		if took > SlowDiskFactor*lats[(len(lats)-1)/2] {
			return true
		}
	}
	return false
}

// keepsMinLive reports whether marking disk id down leaves every PG it is a live member of, leaving or not, with at least min_live live members, by the table's marks and the detector's own.
func (d *Detector) keepsMinLive(id uint32) bool {
	if d.table == nil {
		return true
	}
	for pi := range d.table.Pools {
		p := &d.table.Pools[pi]
		for i := range p.PGs {
			e := &p.PGs[i]
			if slices.ContainsFunc(e.Members, func(m Member) bool { return m.Disk == id && m.Mark != MarkDown }) && d.live(e)-1 < int(p.MinLive) {
				return false
			}
		}
	}
	return true
}

// live counts e's members that neither the table nor the detector has down.
func (d *Detector) live(e *PGEntry) int {
	n := 0
	for _, m := range e.Members {
		if w := d.watch(m.Disk); m.Mark != MarkDown && (w == nil || !w.down) {
			n++
		}
	}
	return n
}

// Held reports whether a PG disk id belongs to, or is leaving, cannot serve while the disk is down, being below min_live by the table's and the detector's marks or waiting in peering for it, and whether placement would not refill the disk's member in such a PG either, as it never does a leaving one, which is known only once every up disk of the pool gave its size.
func (d *Detector) Held(id uint32, now core.Tick) (stopped, unrefilled bool) {
	if d.table == nil {
		return false, false
	}
	for pi := range d.table.Pools {
		p := &d.table.Pools[pi]
		in := d.poolInputs(p.ID)
		for i := range p.PGs {
			e := &p.PGs[i]
			j := slices.IndexFunc(e.Members, func(m Member) bool { return m.Disk == id })
			if j < 0 {
				continue
			}
			waits, refilled := false, false
			if in != nil {
				waits, refilled = refills(in, p.MinLive, e, j, now)
				refilled = (refilled || !waits && !in.sized()) && !e.Members[j].Leaving
			}
			if waits || d.live(e) < int(p.MinLive) {
				stopped, unrefilled = true, unrefilled || !refilled
			}
		}
	}
	return stopped, unrefilled
}

// sized reports whether every up disk of p gave its size, which a new leader hears with its node's first report.
func (p *PoolInputs) sized() bool {
	return !slices.ContainsFunc(p.Disks, func(x Disk) bool { return x.Mark == MarkUp && x.Blocks == 0 })
}

func (d *Detector) poolInputs(id core.PoolID) *PoolInputs {
	for i := range d.pools {
		if d.pools[i].ID == id {
			return &d.pools[i]
		}
	}
	return nil
}
