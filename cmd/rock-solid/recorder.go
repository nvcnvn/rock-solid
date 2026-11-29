package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

const (
	// stemLayout names a recorder file by the UTC time it was opened, so names sort oldest first.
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
	// lost counts the lines of writes that failed, for the next write's Gap line.
	lost uint64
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
		err = appendSynced(r.f, r.size, lines)
	}
	if err != nil {
		r.lost += n
		return err
	}
	r.size += int64(len(lines))
	r.lost = 0
	return nil
}

// appendSynced appends b to f, size bytes long, and syncs it; on a failure it cuts f back to size.
func appendSynced(f *os.File, size int64, b []byte) error {
	_, err := f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if err != nil {
		err = errors.Join(err, f.Truncate(size))
	}
	return err
}

// open opens a new trace file when opens says so.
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
	info, err := f.Stat()
	if err == nil {
		line := append(slices.Clip(doc), '\n')
		if err = appendSynced(f, info.Size(), line); err == nil {
			r.size += int64(len(line))
		}
	}
	return errors.Join(err, f.Close())
}

func (r *recWriter) close() {
	if r.f != nil {
		_ = r.f.Close()
	}
}

// unsteady are the facts keys, beside those ending in _us, whose values move while the cluster's
// state stays: clocks, ages, fill levels, latencies and log indexes.
var unsteady = map[string]bool{"wall": true, "us": true, "fill_blocks": true, "commit": true, "applied": true, "match": true, "in_flight_writes": true}

// steady is a facts document with its unsteady keys left out, so two documents of one state are
// equal; a document that does not decode is itself.
func steady(doc []byte) []byte {
	var v any
	if json.Unmarshal(doc, &v) != nil {
		return doc
	}
	var cut func(any)
	cut = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			for k, e := range x {
				if unsteady[k] || strings.HasSuffix(k, "_us") {
					delete(x, k)
				} else {
					cut(e)
				}
			}
		case []any:
			for _, e := range x {
				cut(e)
			}
		}
	}
	cut(v)
	b, _ := json.Marshal(v)
	return b
}

// recFile is a recorder file: its name, size, and the span it covers, from its opening to the
// next file's.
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
		at, err := time.Parse(stemLayout, stem)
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
