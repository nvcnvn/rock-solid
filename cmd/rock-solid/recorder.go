package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math"
	"math/bits"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/ops"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

const (
	// stemLayout names a recorder file by the UTC time it was opened, so names sort oldest first.
	// One opened while the wall clock reads at or before the newest name's time is named
	// <that time plus 1 µs>-<the time it was opened>, so names keep the order files were written
	// in after the wall clock steps back, and still say when each was opened (stemFrom).
	stemLayout = "20060102T150405.000000Z"
	// rotateAfter is how long a recorder file is written before the next one opens.
	rotateAfter = time.Hour
	// Recorder file suffixes: trace lines, and facts snapshots, one JSON document per line.
	traceSuffix = ".trace"
	factsSuffix = ".facts"
	// recorderLoop is the loop number the recorder's own lines carry.
	recorderLoop = math.MaxUint16
)

// recWriter writes a daemon's recorder files under dir, rotated every rotateAfter or bytes/16, and
// deletes the oldest past keep or bytes.
type recWriter struct {
	dir   string
	keep  time.Duration
	bytes int64
	f     *os.File
	stem  string
	at    time.Time
	size  int64
	// lost counts the lines of writes that failed, for the next write's Gap line, and lostTotal
	// since the writer started.
	lost, lostTotal uint64
}

// opens reports whether a write at now opens a new file.
func (r *recWriter) opens(now time.Time) bool {
	return r.f == nil || now.Sub(r.at) >= rotateAfter || r.size >= max(r.bytes/16, 1)
}

// write appends lines to the current trace file and syncs it, opening a new one first when opens
// says so. A write that fails is cut back off the file, so no partial line stays, and the next
// write's lines follow a Gap line at tick, on the recorder's loop, counting the lines lost.
func (r *recWriter) write(now time.Time, tick core.Tick, lines []byte) error {
	n := uint64(bytes.Count(lines, []byte("\n")))
	if r.lost > 0 {
		gap := trace.Record{Tick: tick, Loop: recorderLoop, Name: trace.OutGap, Fields: [trace.MaxFields]uint64{r.lost}}
		lines = append(append(gap.Append(nil), '\n'), lines...)
	}
	err := r.open(now)
	if err == nil {
		err = appendSynced(r.f, lines)
	}
	if err != nil {
		r.lost += n
		r.lostTotal += n
		return err
	}
	r.size += int64(len(lines))
	r.lost = 0
	return nil
}

// appendSynced appends b to f and syncs it; on a failure it cuts f back to its size before.
func appendSynced(f *os.File, b []byte) error {
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if _, err = f.Write(b); err == nil {
		err = f.Sync()
	}
	if err != nil {
		err = errors.Join(err, f.Truncate(info.Size()))
	}
	return err
}

// open opens a new trace file when opens says so, named after every file in dir.
func (r *recWriter) open(now time.Time) error {
	if r.opens(now) {
		if r.f != nil {
			_ = r.f.Close()
			r.f = nil
		}
		if err := os.MkdirAll(r.dir, 0o750); err != nil {
			return err
		}
		stem := now.UTC().Format(stemLayout)
		if fs, err := recFiles(r.dir, now); err == nil && len(fs) > 0 {
			if last, _ := time.Parse(stemLayout, fs[len(fs)-1].stem[:len(stemLayout)]); stem <= last.Format(stemLayout) {
				stem = last.Add(time.Microsecond).Format(stemLayout) + "-" + stem
			}
		}
		f, err := os.OpenFile(filepath.Join(r.dir, stem+traceSuffix), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o640)
		if err != nil {
			return err
		}
		r.f, r.stem, r.at, r.size = f, stem, now, 0
		return r.prune(now)
	}
	return nil
}

// writeFacts appends a facts document to the current file's facts file.
func (r *recWriter) writeFacts(doc []byte) error {
	if r.f == nil {
		return errors.New("recorder: no file open")
	}
	f, err := os.OpenFile(filepath.Join(r.dir, r.stem+factsSuffix), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o640)
	if err != nil {
		return err
	}
	line := append(slices.Clip(doc), '\n')
	if err = appendSynced(f, line); err == nil {
		r.size += int64(len(line))
	}
	return errors.Join(err, f.Close())
}

func (r *recWriter) close() {
	if r.f != nil {
		_ = r.f.Close()
	}
}

// steady is a facts document with what moves while the cluster's state stays left out or made
// coarse, so two documents of one state are equal: clocks, heartbeat, lease, error, SMART and leader change ages, bytes
// written, recovery rates and throughput, writes in flight, log LSNs, eviction asks', lost sends' and no_buffer closes' ages, and a mount's
// session ages, answer counts and rate, request ages and state dump (its lease clocks) left out; I/O, a mount's and the oldest primary write ages,
// member latencies in bands from 4 ms, sends lost, no_buffer closes and queued log items in bands, log lags in bands from 64 entries,
// fill and held blocks in sixteenths, a disk's merge and cleaner ages left out below ops.StuckWork and in bands past it.
// A value keeps the band last, the steady form of the document last written, gave it until it leaves that band by a
// margin (stick), so a value on a band's edge does not write a document each minute. A document that does not decode is itself.
func steady(doc, last []byte) []byte {
	var f, was ops.Facts
	if json.Unmarshal(doc, &f) != nil {
		return doc
	}
	if json.Unmarshal(last, &was) != nil {
		was = ops.Facts{}
	}
	f.Node.UptimeUs, f.Node.BootUs, f.Node.RawUs, f.Node.BuiltUs, f.Node.Wall = 0, 0, 0, 0, ""
	for i := range f.Disks {
		d, w := &f.Disks[i], at(was.Disks, i)
		d.Fill = stick(w.Fill, d.Fill, d.Blocks/64, func(v uint64) uint64 { return sixteenths(v, d.Blocks) })
		d.OldestIOUs = core.Tick(stickBand(uint64(w.OldestIOUs), uint64(d.OldestIOUs)>>12))
		d.OldestJobUs, d.IndexOverUs = stuckAge(w.OldestJobUs, d.OldestJobUs), stuckAge(w.IndexOverUs, d.IndexOverUs)
		d.ReadPerSec, d.WrittenPerSec = 0, 0
		s := &d.Space
		s.DurableLSN, s.NamedLSN, s.FloorLSN, s.NewestReplayLSN = 0, 0, 0, 0
		s.StalledUs = stuckAge(w.Space.StalledUs, s.StalledUs)
		s.Queued = uint32(stickBand(uint64(w.Space.Queued), uint64(s.Queued)))
		h := &d.Health
		h.IOErrorAgeUs, h.ChecksumErrorAgeUs, h.WrittenBytes, h.WrittenDayBytes, h.RecoveryRate, h.SMARTAgeUs = 0, 0, 0, 0, 0, 0
		for j := range d.MemberAckUs {
			d.MemberAckUs[j].Us = core.Tick(stickBand(uint64(at(w.MemberAckUs, j).Us), uint64(d.MemberAckUs[j].Us)>>12))
		}
	}
	for i := range f.Members {
		m := &f.Members[i]
		m.InFlight, m.Writes, m.OldestWriteHeld, m.OldestWriteWaits = 0, 0, false, nil
		m.OldestWriteAgeUs = core.Tick(stickBand(uint64(at(was.Members, i).OldestWriteAgeUs), uint64(m.OldestWriteAgeUs)>>12))
	}
	for i := range f.Links {
		l := &f.Links[i]
		l.SendsLost, l.SendLostAgeUs = stickBand(at(was.Links, i).SendsLost, l.SendsLost), 0
		l.NoBuffer, l.NoBufferAgeUs = uint32(stickBand(uint64(at(was.Links, i).NoBuffer), uint64(l.NoBuffer))), 0
		l.OverLimit, l.OverLimitAgeUs = uint32(stickBand(uint64(at(was.Links, i).OverLimit), uint64(l.OverLimit))), 0
	}
	for i := range f.Dropped {
		f.Dropped[i].Frames = stickBand(at(was.Dropped, i).Frames, f.Dropped[i].Frames)
	}
	for i := range f.Mounts {
		m := &f.Mounts[i]
		m.SessionAgeUs, m.PreviousFencedAgeUs, m.Answered, m.AnsweredPerSec, m.InHand = 0, 0, 0, 0, nil
		for j := range m.Failed {
			m.Failed[j].AgeUs = 0
		}
		if m.Resume != nil {
			m.Resume.AgeUs = 0
		}
		if m.Takeover != nil {
			m.Takeover.Host.AgeUs = 0
		}
		m.OldestAgeUs = core.Tick(stickBand(uint64(at(was.Mounts, i).OldestAgeUs), uint64(m.OldestAgeUs)>>12))
		for j := range m.Ops {
			m.Ops[j].AgeUs = 0
		}
	}
	for i := range f.Evicted {
		f.Evicted[i].AgeUs = 0
	}
	for i := range f.Replicas {
		r, w := &f.Replicas[i], at(was.Replicas, i)
		for j := range r.Followers {
			r.Followers[j].Match = stickBand(at(w.Followers, j).Match, lag(r.Commit, r.Followers[j].Match)>>6)
		}
		r.Commit, r.Applied, r.HaltAgeUs = 0, stickBand(w.Applied, lag(r.Commit, r.Applied)>>6), 0
		for j := range r.LeaderChanges {
			r.LeaderChanges[j].AgeUs = 0
		}
	}
	f.Session.LeaseLeftUs, f.Session.RenewalAgeUs = 0, 0
	if f.Ctl != nil {
		for i := range f.Ctl.Disks {
			f.Ctl.Disks[i].DownAgeUs = 0
		}
	}
	if f.Leader != nil {
		var wasPools []ops.PoolState
		if was.Leader != nil {
			wasPools = was.Leader.Pools
		}
		for i := range f.Leader.Disks {
			f.Leader.Disks[i].HeardAgeUs, f.Leader.Disks[i].DownAgeUs = 0, 0
		}
		for i := range f.Leader.Refused {
			f.Leader.Refused[i].AgeUs = 0
		}
		for i := range f.Leader.Pools {
			p, w := &f.Leader.Pools[i], at(wasPools, i)
			of := func(v uint64) uint64 { return sixteenths(v, p.Capacity) }
			for j := range p.UnheardFrom {
				p.UnheardFrom[j].RenewedAgeUs = min(p.UnheardFrom[j].RenewedAgeUs, 1)
			}
			p.Held, p.Available = stick(w.Held, p.Held, p.Capacity/64, of), stick(w.Available, p.Available, p.Capacity/64, of)
		}
	}
	b, _ := json.Marshal(f)
	return b
}

// stick is v's band by bandOf, or was, the band the last document written gave it, while v stays
// within margin of was's range.
func stick(was, v, margin uint64, bandOf func(uint64) uint64) uint64 {
	if b := bandOf(v); b == was || bandOf(v-min(v, margin)) > was || bandOf(v+margin) < was {
		return b
	}
	return was
}

// stickBand is stick for band, with a margin of a quarter of v.
func stickBand(was, v uint64) uint64 { return stick(was, v, v/4, band) }

// stuckAge is age in bands past ops.StuckWork and 0 below it, where a busy healthy disk's ages move each read.
func stuckAge(was, age core.Tick) core.Tick {
	if age < ops.StuckWork {
		return 0
	}
	return core.Tick(stickBand(uint64(was), uint64(age)>>12))
}

// at is s[i], the zero value past s's end.
func at[T any](s []T, i int) T {
	var zero T
	if i < len(s) {
		return s[i]
	}
	return zero
}

// band is v's band, each four times as wide as the one below: 0 for 0, 1 for 1 to 3, 2 for 4 to 15.
func band(v uint64) uint64 { return uint64(bits.Len64(v)+1) / 2 }

// lag is how far b trails a, 0 for none.
func lag(a, b uint64) uint64 { return a - min(a, b) }

// sixteenths is part of whole in sixteenths, part itself for no whole.
func sixteenths(part, whole uint64) uint64 {
	if whole == 0 {
		return part
	}
	return part * 16 / whole
}

// recFile is a recorder file: its name, size, and the span it covers, from its opening to the
// next file's by name, on the wall clock, so after a step back the span can end before it starts.
type recFile struct {
	Name  string    `json:"name"`
	Bytes int64     `json:"bytes"`
	From  time.Time `json:"from"`
	Until time.Time `json:"until"`
	stem  string
}

// recFiles are the recorder files in dir, oldest first; the newest covers until now.
func recFiles(dir string, now time.Time) ([]recFile, error) {
	es, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var fs []recFile
	for _, e := range es {
		stem, ok := strings.CutSuffix(e.Name(), traceSuffix)
		if !ok {
			stem, ok = strings.CutSuffix(e.Name(), factsSuffix)
		}
		at, err := stemFrom(stem)
		info, ierr := e.Info()
		if !ok || err != nil || ierr != nil || !e.Type().IsRegular() {
			continue
		}
		fs = append(fs, recFile{Name: e.Name(), Bytes: info.Size(), From: at, stem: stem})
	}
	slices.SortFunc(fs, func(a, b recFile) int { return strings.Compare(a.Name, b.Name) })
	for i := range fs {
		fs[i].Until = now
		for _, g := range fs[i+1:] {
			if g.stem != fs[i].stem {
				fs[i].Until = g.From
				break
			}
		}
	}
	return fs, nil
}

// stemFrom is when the recorder file of stem was opened: stem itself in stemLayout, or the part
// after the order time and its "-".
func stemFrom(stem string) (time.Time, error) {
	order, at, stepped := strings.Cut(stem, "-")
	if _, err := time.Parse(stemLayout, order); err != nil || !stepped {
		return time.Parse(stemLayout, stem)
	}
	return time.Parse(stemLayout, at)
}

// retired are the files of fs, oldest first, to delete: oldest first while they hold more than
// bytes, and any that ended before keep ago; files of stem current are kept.
func retired(fs []recFile, now time.Time, keep time.Duration, bytes int64, current string) []string {
	var total int64
	for _, f := range fs {
		total += f.Bytes
	}
	var out []string
	for _, f := range fs {
		if f.stem == current || total <= bytes && !f.Until.Before(now.Add(-keep)) {
			continue
		}
		out = append(out, f.Name)
		total -= f.Bytes
	}
	return out
}

func (r *recWriter) prune(now time.Time) error {
	fs, err := recFiles(r.dir, now)
	if err != nil {
		return err
	}
	var errs []error
	for _, name := range retired(fs, now, r.keep, r.bytes, r.stem) {
		errs = append(errs, os.Remove(filepath.Join(r.dir, name)))
	}
	return errors.Join(errs...)
}

// recorderConfig is a daemon's flight recorder settings.
type recorderConfig struct {
	// Dir is where the recorder writes its files, "" for no files; Records is trace_records, 0 for its default.
	Dir     string
	Records int
	Keep    time.Duration
	Bytes   int64
}

func (c *recorderConfig) flags(fs *flag.FlagSet) {
	fs.StringVar(&c.Dir, "recorder", defaultRecorder, "the directory the flight recorder writes its files in, <node> standing for -node; empty for none, the memory rings staying on")
	fs.IntVar(&c.Records, "trace-records", trace.DefaultRecords, "the records each loop's memory ring holds, 64 bytes each, counted in -memory")
	fs.DurationVar(&c.Keep, "recorder-keep", 7*24*time.Hour, "how long the recorder keeps its files")
	fs.Int64Var(&c.Bytes, "recorder-bytes", 2<<30, "the most bytes the recorder's files hold; the oldest are deleted past it or -recorder-keep")
}

// defaultRecorder is -recorder's default: the daemon has no state directory of its own, and
// /var/lib is where a host keeps a service's state.
const defaultRecorder = "/var/lib/rock-solid/recorder/<node>"

// place puts node in place of <node> in c's directory.
func (c *recorderConfig) place(node uint) {
	c.Dir = strings.ReplaceAll(c.Dir, "<node>", strconv.FormatUint(uint64(node), 10))
}

func (c recorderConfig) check() error {
	if c.Records <= 0 || c.Records > 1<<26 || c.Keep <= 0 || c.Bytes <= 0 {
		return fmt.Errorf("-trace-records %d, -recorder-keep %v or -recorder-bytes %d is not positive, or -trace-records is past %d", c.Records, c.Keep, c.Bytes, 1<<26)
	}
	return nil
}

// daemonRules are the trace rules that hold over a daemon's lines, which start mid-history.
func daemonRules() []trace.Rule {
	return []trace.Rule{trace.OneWritevPerFD(), trace.OneEpollWaitPerPass()}
}
