package main

import (
	"cmp"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/trace"
	"golang.org/x/sys/unix"
)

const (
	// keptRecords is the records a loop's kept ring holds, its persisted records of about a second.
	keptRecords = 4096
	// recorderLoop is the loop number the recorder's own lines carry.
	recorderLoop = math.MaxUint16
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

// clockLine appends the line pairing the clocks, by the process's run ID.
func clockLine(b []byte, boot, raw core.Tick, wall time.Time, run uint64) []byte {
	r := trace.Record{Tick: boot, Loop: recorderLoop, Name: trace.OutClock, Fields: [trace.MaxFields]uint64{uint64(boot), uint64(raw), uint64(wall.UnixMicro()), run}}
	return append(r.Append(b), '\n')
}

func (c recorderConfig) writer() *recWriter {
	return &recWriter{dir: c.Dir, keep: c.Keep, bytes: c.Bytes}
}

// startRecorder starts the recorder's writer if c names a directory; closing the channel returned stops it.
func (s *facts) startRecorder(c recorderConfig) chan struct{} {
	stop := make(chan struct{})
	if c.Dir != "" {
		go s.record(c.writer(), stop)
	}
	return stop
}

// record writes the recorder's files until stop closes: each second every loop's new kept records,
// and each minute and at each new file a clock line, read on loop 0, and each minute the facts.
func (s *facts) record(rec *recWriter, stop <-chan struct{}) {
	defer rec.close()
	t := time.NewTicker(time.Second)
	defer t.Stop()
	var lines, clock []byte
	var minute time.Time
	var failed error
	for {
		select {
		case <-stop:
			return
		case <-t.C:
		}
		var boot, raw core.Tick
		var wall time.Time
		late := s.gather(func(i int, ctx *core.Context) {
			s.rings[i].drain(ctx, uint16(i))
			if i == 0 {
				boot, raw, wall = ctx.Now, ctx.Raw, time.Now()
			}
		})
		now := time.Now()
		if !slices.Contains(late, 0) {
			clock = clockLine(clock[:0], boot, raw, wall, s.run)
		}
		lines = lines[:0]
		facts := now.Sub(minute) >= time.Minute
		if facts || rec.opens(now) {
			lines, minute = append(lines, clock...), now
		}
		for i, r := range s.rings {
			if !slices.Contains(late, uint32(i)) {
				lines = append(lines, r.drained...)
				r.drained = r.drained[:0]
			}
		}
		err := rec.write(now, lines)
		if err == nil && facts {
			var doc []byte
			if doc, err = s.answer(stop, factsKey{}, s.facts); err == nil {
				err = rec.writeFacts(doc)
			}
		}
		if err != nil && failed == nil {
			log.Printf("recorder: %v", err)
		}
		failed = err
	}
}

// serveRings answers GET /rings: every loop's ring, dumped on its loop, oldest first; the loops
// that did not answer in time are in the X-Unanswered-Loops header.
func (s *facts) serveRings(w http.ResponseWriter) {
	dumps := make([][]byte, len(s.rings))
	late := s.gather(func(i int, _ *core.Context) { dumps[i] = s.rings[i].ring.Dump(nil) })
	var ls []string
	for _, i := range late {
		ls = append(ls, strconv.Itoa(int(i)))
	}
	w.Header().Set("Content-Type", "text/plain")
	w.Header().Set("X-Unanswered-Loops", strings.Join(ls, ","))
	for i, d := range dumps {
		if !slices.Contains(late, uint32(i)) {
			_, _ = w.Write(d)
		}
	}
}

// serveRecorder answers GET /recorder, the recorder's files as JSON, and /recorder/<name>, one of them.
func (s *facts) serveRecorder(w http.ResponseWriter, r *http.Request) {
	if s.recDir == "" {
		http.Error(w, "the node runs with no -recorder", http.StatusNotFound)
		return
	}
	fs, err := recFiles(s.recDir, time.Now())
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
		http.ServeFile(w, r, filepath.Join(s.recDir, name))
	default:
		http.NotFound(w, r)
	}
}
