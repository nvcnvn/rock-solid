package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/ops"
	"github.com/nvcnvn/rock-solid/internal/trace"
	"golang.org/x/sys/unix"
)

const (
	// keptRecords is the records a loop's kept ring holds, its persisted records of about a second.
	keptRecords = 4096
)

// rings are a loop's trace ring and its kept ring, in memory mapped outside the Go heap, and what
// its recorder drained of the kept ring but has not yet written.
type rings struct {
	ring, kept *trace.Ring
	mem        [2][]byte
	from       uint64
	drained    []byte
}

// newRings maps the rings of a loop whose ring holds records, trace.DefaultRecords if 0, counted in limit.
func newRings(records int, limit *heapLimit) (*rings, error) {
	records = cmp.Or(records, trace.DefaultRecords)
	r := &rings{}
	for i, n := range []int{records, keptRecords} {
		mem, err := unix.Mmap(-1, 0, n*trace.RecordSize, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANON)
		if err != nil {
			r.close()
			return nil, fmt.Errorf("trace ring: %w", err)
		}
		r.mem[i] = mem
		limit.add(len(mem))
	}
	r.ring, _ = trace.NewRing(r.mem[0])
	r.kept, _ = trace.NewRing(r.mem[1])
	return r, nil
}

func (r *rings) close() {
	for _, m := range r.mem {
		if m != nil {
			_ = unix.Munmap(m)
		}
	}
}

// drain copies the kept ring's new records after what was drained before, on the loop that owns it.
func (r *rings) drain(ctx *core.Context, loop uint16) {
	r.drained, r.from = r.kept.Drain(r.drained, r.from, trace.Record{Tick: ctx.Now, Loop: loop})
}

// clockLine appends the line pairing the clocks, by the process's run ID, with the stall before it.
func clockLine(b []byte, boot, raw core.Tick, wall time.Time, run uint64, stalled time.Duration) []byte {
	r := trace.Record{Tick: boot, Loop: recorderLoop, Name: trace.OutClock,
		Fields: [trace.MaxFields]uint64{uint64(boot), uint64(raw), uint64(wall.UnixMicro()), run, uint64(stalled.Microseconds())}}
	return append(r.Append(b), '\n')
}

// stallLine is the stall past which a clock line records it.
const stallLine = 2 * time.Second

func (c recorderConfig) writer() *recWriter {
	return &recWriter{dir: c.Dir, keep: c.Keep, bytes: c.Bytes}
}

// beatPeriod is how often the recorder's heartbeat ticks.
const beatPeriod = 100 * time.Millisecond

// startRecorder starts the recorder's writer and heartbeat if c names a directory; the function
// returned stops them and waits for both to end, so neither posts a loop after it returns.
func (s *facts) startRecorder(c recorderConfig) func() {
	stop := make(chan struct{})
	var wg sync.WaitGroup
	if c.Dir != "" {
		wg.Go(func() { s.beat(stop) })
		wg.Go(func() { s.record(c.writer(), stop) })
	}
	return func() {
		close(stop)
		wg.Wait()
	}
}

// beat keeps in s.paused the longest time between its ticks past beatPeriod, and in s.waited0 the
// longest loop 0 held the call it posts at a tick while none is pending, until stop closes. It
// waits on nothing else, so only a process standing still lengthens the first, and a stall of loop
// 0 is timed even while the recorder is held up, as a slow disk's sync holds it.
func (s *facts) beat(stop <-chan struct{}) {
	t := time.NewTicker(beatPeriod)
	defer t.Stop()
	last := time.Now()
	var pending atomic.Bool
	for {
		select {
		case <-stop:
			return
		case <-t.C:
		}
		now := time.Now()
		raise(&s.paused, int64(now.Sub(last)-beatPeriod))
		last = now
		if pending.CompareAndSwap(false, true) {
			s.mails[0].post(func(*core.Context) {
				raise(&s.waited0, int64(time.Since(now)))
				pending.Store(false)
			})
		}
	}
}

// record writes the recorder's files until stop closes: each second every loop's new kept records,
// and each minute, at the head of each file and after a stall a clock line, read on loop 0, and
// the facts, read each minute, at the head of each file and whenever their steady state changed,
// and at once whenever the node's session or its hold of the lease changes.
// A stall is the longer of the heartbeat's longest pause, which a stopped process makes, and the
// longest loop 0 held the heartbeat's call, which a stuck pass does.
// Nothing is written until a clock line has been read.
func (s *facts) record(rec *recWriter, stop <-chan struct{}) {
	defer rec.close()
	t := time.NewTicker(time.Second)
	defer t.Stop()
	var lines, clock, factsWritten []byte
	var factsStem string
	var minute time.Time
	var at core.Tick
	var sess, sessWritten uint64
	var failed error
	for {
		select {
		case <-stop:
			return
		case <-t.C:
		}
		var boot, raw core.Tick
		var wall time.Time
		var cur uint64
		late := s.gather(stop, func(i int, ctx *core.Context) {
			s.rings[i].drain(ctx, uint16(i))
			if i == 0 {
				boot, raw, wall = ctx.Now, ctx.Raw, time.Now()
				if s.session != nil {
					cur = s.session(ctx)
				}
			}
		})
		now := time.Now()
		var stalled time.Duration
		if !slices.Contains(late, 0) {
			if stalled = time.Duration(max(s.paused.Swap(0), s.waited0.Swap(0))); stalled <= stallLine {
				stalled = 0
			}
			clock, at, sess = clockLine(clock[:0], boot, raw, wall, s.run, stalled), boot, cur
		}
		if len(clock) == 0 {
			continue
		}
		lines = lines[:0]
		moved := sess != sessWritten
		facts := now.Sub(minute) >= time.Minute || moved
		if facts || stalled > 0 || rec.opens(now) || rec.size == 0 {
			lines = append(lines, clock...)
		}
		if facts {
			minute = now
		}
		for i, r := range s.rings {
			if !slices.Contains(late, uint32(i)) {
				lines = append(lines, r.drained...)
				r.drained = r.drained[:0]
			}
		}
		err := rec.write(now, at, lines)
		if err == nil && facts {
			var doc []byte
			if doc, _, err = s.answer(stop, factsKey{}, s.facts); err == nil {
				if k := steady(doc, factsWritten); moved || rec.stem != factsStem || !bytes.Equal(k, factsWritten) {
					if err = rec.writeFacts(doc); err == nil {
						factsWritten, factsStem = k, rec.stem
					}
				}
				if err == nil {
					sessWritten = sess
				}
			}
		}
		if err != nil && failed == nil {
			log.Printf("recorder: %v", err)
		}
		failed = err
		h := ops.Recorder{Dir: rec.dir, LinesLost: rec.lostTotal}
		if err != nil {
			h.Error = err.Error()
		}
		s.health.Store(&h)
	}
}

// serveRings answers GET /rings: every loop's ring, dumped on its loop, oldest first; the loops
// that did not answer in time are in the X-Unanswered-Loops header.
func (s *facts) serveRings(w http.ResponseWriter) {
	dumps := make([][]byte, len(s.rings))
	late := s.gather(nil, func(i int, _ *core.Context) { dumps[i] = s.rings[i].ring.Dump(nil) })
	var ls []string
	for _, i := range late {
		ls = append(ls, strconv.Itoa(int(i)))
	}
	w.Header().Set("Content-Type", "text/plain")
	w.Header().Set("X-Unanswered-Loops", strings.Join(ls, ","))
	for i := range dumps {
		if !slices.Contains(late, uint32(i)) {
			_, _ = w.Write(dumps[i])
		}
	}
}

// serveRecorder answers GET /recorder, the recorder's files as JSON, and /recorder/<name>, one of them.
func (s *facts) serveRecorder(w http.ResponseWriter, r *http.Request) {
	if s.recorder.Dir == "" {
		http.Error(w, "the node runs with no -recorder", http.StatusNotFound)
		return
	}
	fs, err := recFiles(s.recorder.Dir, time.Now())
	if err != nil && !os.IsNotExist(err) {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	name, one := strings.CutPrefix(r.URL.Path, "/recorder/")
	switch {
	case r.URL.Path == "/recorder":
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(append([]recFile{}, fs...))
	case one && slices.ContainsFunc(fs, func(f recFile) bool { return f.Name == name }):
		http.ServeFile(w, r, filepath.Join(s.recorder.Dir, name))
	default:
		http.NotFound(w, r)
	}
}
