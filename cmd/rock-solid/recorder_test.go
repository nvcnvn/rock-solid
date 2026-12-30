package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/ops"
)

// Files past recorder_bytes or ended before recorder_keep ago are deleted, oldest first, as the
// next file opens, and the file being written never is.
func TestRecorderRetention(t *testing.T) {
	line := bytes.Repeat([]byte("x"), 299)
	line = append(line, '\n')
	t0 := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	run := func(keep time.Duration, limit int64) (all, left []string) {
		w := &recWriter{dir: t.TempDir(), keep: keep, bytes: limit}
		defer w.close()
		for i := range 10 {
			at := t0.Add(time.Duration(i) * time.Hour)
			if err := w.write(at, 0, line); err != nil {
				t.Fatal(err)
			}
			if i%2 == 0 {
				if err := w.writeFacts([]byte("{}")); err != nil {
					t.Fatal(err)
				}
			}
			all = append(all, at.Format(stemLayout))
		}
		fs, err := recFiles(w.dir, t0.Add(9*time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range fs {
			if left = append(left, f.stem); len(left) > 1 && left[len(left)-2] == f.stem {
				left = left[:len(left)-1]
			}
		}
		return all, left
	}
	all, left := run(24*time.Hour, 1000)
	if !slices.Equal(left, all[6:]) {
		t.Fatalf("over 1,000 bytes of 300-byte files kept %v, want the newest three before the last opened, of %v", left, all)
	}
	all, left = run(5*time.Hour, 1<<30)
	if !slices.Equal(left, all[3:]) {
		t.Fatalf("a 5 h keep kept %v, want those ended since hour 4 of %v", left, all)
	}
	all, left = run(time.Nanosecond, 1)
	if !slices.Equal(left, all[9:]) {
		t.Fatalf("limits nothing meets kept %v, want the file being written", left)
	}
}

// A write the disk refuses part way, here past the file size limit, is cut back off the file, so
// no partial line stays, after a facts snapshot too, and the next write opens with a Gap line
// counting the lines it lost.
func TestRecorderWriteFailureLeavesAGap(t *testing.T) {
	w := &recWriter{dir: t.TempDir(), keep: time.Hour, bytes: 1 << 30}
	defer w.close()
	t0 := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	head := "0 65535 output pass=0 Clock boot=0 raw=0 wall=1 run=1 stalled=0\n"
	if err := w.write(t0, 5, []byte(head)); err != nil {
		t.Fatal(err)
	}
	if err := w.writeFacts([]byte(`{"node":{"id":2}}`)); err != nil {
		t.Fatal(err)
	}
	var old syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &old); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &syscall.Rlimit{Cur: uint64(len(head)) + 30, Max: old.Max}); err != nil {
		t.Fatal(err)
	}
	err := w.write(t0.Add(time.Second), 6, []byte("10 1 event pass=1 Resumed\n11 1 event pass=2 Resumed\n12 1 event pass=3 Resumed\n"))
	if rerr := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &old); rerr != nil {
		t.Fatal(rerr)
	}
	if err == nil {
		t.Fatal("a write past the file size limit succeeded")
	}
	if err := w.write(t0.Add(2*time.Second), 7, []byte("13 1 event pass=4 Resumed\n")); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(w.dir, t0.Format(stemLayout)+traceSuffix))
	if want := head + "7 65535 output pass=0 Gap lost=3\n13 1 event pass=4 Resumed\n"; err != nil || string(b) != want {
		t.Fatalf("the file holds %q (%v), want %q", b, err, want)
	}
}

// Facts of an idle or steadily busy node, which differ in clocks, small ages, latencies, fill and
// log lags, are one steady state the recorder does not write again; a hung I/O, an apply or a
// follower falling behind, a slow member, a disk filling or a new leader is a new one.
func TestRecorderFactsSteady(t *testing.T) {
	facts := func(change func(*ops.Facts)) []byte {
		f := ops.Facts{
			Node:    ops.Node{ID: 2, UptimeUs: 5, Wall: "10:00"},
			Disks:   []ops.Disk{{State: "up", Blocks: 1000, Fill: 7, OldestIOUs: 100, MemberAckUs: []ops.Latency{{Disk: 3, Us: 40}}}},
			Members: []ops.Member{{Disk: 1, InFlight: 3, Writes: 3, OldestWriteAgeUs: 900, OldestWriteWaits: []uint32{2}}},
			Links:   []ops.Link{{Node: 3, SendsLost: 4, SendLostAgeUs: 10}},
			Dropped: []ops.DroppedFrames{{Kind: "heartbeat", Frames: 4}},
			Evicted: []ops.EvictAsk{{Session: 6, Group: 3, AgeUs: 10}},
			Replicas: []ops.Replica{{Leader: 4, Term: 2, Commit: 9, Applied: 9, Followers: []ops.Follower{{ID: 5, Match: 9, Live: true}},
				LeaderChanges: []ops.LeaderChange{{Term: 2, Leader: 4, AgeUs: 10}}}},
			Leader: &ops.Leader{Pools: []ops.PoolState{{Capacity: 1000, Held: 7, Available: 993}}},
		}
		change(&f)
		b, err := json.Marshal(f)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	base := steady(facts(func(*ops.Facts) {}), nil)
	same := map[string]func(*ops.Facts){
		"idle a minute on": func(f *ops.Facts) {
			f.Node.UptimeUs, f.Node.Wall, f.Replicas[0].LeaderChanges[0].AgeUs = 60_000_005, "10:01", 60_000_010
		},
		"steadily busy": func(f *ops.Facts) {
			f.Disks[0].Fill, f.Disks[0].OldestIOUs, f.Disks[0].MemberAckUs[0].Us = 30, 900, 70
			f.Members[0].InFlight, f.Members[0].Writes, f.Members[0].OldestWriteAgeUs, f.Members[0].OldestWriteHeld, f.Members[0].OldestWriteWaits = 12, 12, 3000, true, nil
			f.Links[0].SendsLost, f.Links[0].SendLostAgeUs, f.Evicted[0].AgeUs = 5, 60_000_000, 60_000_000
			f.Dropped[0].Frames = 5
			r := &f.Replicas[0]
			r.Commit, r.Applied, r.Followers[0].Match = 100_000, 99_990, 99_980
			f.Leader.Pools[0].Held, f.Leader.Pools[0].Available = 30, 970
		},
	}
	for name, change := range same {
		if k := steady(facts(change), nil); !bytes.Equal(k, base) {
			t.Errorf("%s: steady state %s, want %s", name, k, base)
		}
	}
	changed := map[string]func(*ops.Facts){
		"a hung I/O":        func(f *ops.Facts) { f.Disks[0].OldestIOUs = 1_000_000 },
		"a stuck write":     func(f *ops.Facts) { f.Members[0].OldestWriteAgeUs = 6_000_000 },
		"sends lost":        func(f *ops.Facts) { f.Links[0].SendsLost = 400 },
		"frames dropped":    func(f *ops.Facts) { f.Dropped[0].Frames = 400 },
		"an eviction asked": func(f *ops.Facts) { f.Evicted = append(f.Evicted, ops.EvictAsk{Session: 7}) },
		"an apply behind":   func(f *ops.Facts) { f.Replicas[0].Commit = 10_009 },
		"a follower behind": func(f *ops.Facts) { r := &f.Replicas[0]; r.Commit, r.Applied = 10_009, 10_009 },
		"a slow member":     func(f *ops.Facts) { f.Disks[0].MemberAckUs[0].Us = 400_000 },
		"a disk filling":    func(f *ops.Facts) { f.Disks[0].Fill = 100 },
		"a pool filling":    func(f *ops.Facts) { f.Leader.Pools[0].Held, f.Leader.Pools[0].Available = 100, 900 },
		"a new leader": func(f *ops.Facts) {
			r := &f.Replicas[0]
			r.Leader, r.LeaderChanges = 5, append([]ops.LeaderChange{{Term: 3, Leader: 5}}, r.LeaderChanges...)
		},
	}
	for name, change := range changed {
		if k := steady(facts(change), nil); bytes.Equal(k, base) {
			t.Errorf("%s: steady state %s, the same as before it", name, k)
		}
	}
}

// A value on a band's edge keeps the band the last written document gave it, so it writes no
// document each minute; one that leaves the band by more than the margin is a new steady state.
func TestRecorderFactsSteadyKeepsABandOnItsEdge(t *testing.T) {
	doc := func(ioUs core.Tick, fill uint64) []byte {
		b, err := json.Marshal(ops.Facts{Disks: []ops.Disk{{Blocks: 1600, Fill: fill, OldestIOUs: ioUs}}})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	written := steady(doc(15<<12, 99), nil)
	for _, edge := range [][]byte{doc(16<<12, 100), doc(18<<12, 104), doc(13<<12, 96)} {
		if k := steady(edge, written); !bytes.Equal(k, written) {
			t.Errorf("a value on its band's edge: steady state %s, want %s", k, written)
		}
	}
	for _, left := range [][]byte{doc(24<<12, 99), doc(15<<12, 130)} {
		if k := steady(left, written); bytes.Equal(k, written) {
			t.Errorf("a value past the margin: steady state %s, the same as before it", k)
		}
	}
}

// A mount answering requests, as kubelet's volume stats keep one doing, changes only its counters
// and ages between two reads of one state; steady must leave them out, or a node with a mount
// writes a facts snapshot each minute.
func TestRecorderFactsSteadyLeavesOutAMountsCountersAndAges(t *testing.T) {
	doc := func(age core.Tick, answered uint64) []byte {
		b, err := json.Marshal(ops.Facts{Mounts: []ops.Mount{{Volume: 3, State: "mounted", SessionAgeUs: age, Answered: answered, AnsweredPerSec: answered / 60,
			Failed: []ops.MountFailed{{Why: ops.FailedLost, Count: 1, AgeUs: age}}, Resume: &ops.MountResume{AgeUs: age}, Takeover: &ops.MountTakeover{Host: ops.MountResume{AgeUs: age}}}}})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	written := steady(doc(60_000_000, 600), nil)
	if k := steady(doc(120_000_000, 1200), written); !bytes.Equal(k, written) {
		t.Errorf("a mount a minute later, in the same state: steady state %s, want %s", k, written)
	}
}

// A disk merging steadily, read a minute apart, is one steady state: a merge step out for tens of
// milliseconds, its index over the runs it keeps for a few seconds between two steps, or its
// throughput, does not write a facts document each minute; a merge stuck past ops.StuckWork does.
func TestRecorderFactsSteadyLeavesOutAHealthyDisksWorkAges(t *testing.T) {
	doc := func(over, job core.Tick) []byte {
		b, err := json.Marshal(ops.Facts{Disks: []ops.Disk{{Blocks: 1600, IndexRuns: 4, IndexRunLimit: 3, IndexOverUs: over, OldestJobUs: job,
			ReadPerSec: uint64(job), WrittenPerSec: uint64(over)}}})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	written := steady(doc(200_000, 0), nil)
	for _, later := range [][]byte{doc(3_000_000, 40_000), doc(0, 0), doc(9_000_000, 300_000)} {
		if k := steady(later, written); !bytes.Equal(k, written) {
			t.Errorf("a busy healthy disk a minute later reads %s in its steady form, the one written %s", k, written)
		}
	}
	stalled := func(us core.Tick) []byte {
		b, err := json.Marshal(ops.Facts{Disks: []ops.Disk{{Blocks: 1600, Space: ops.LogSpace{Stalled: true, StalledUs: us}}},
			Leader: &ops.Leader{Pools: []ops.PoolState{{Pool: 1, UnheardFrom: []ops.UnheardMount{{Session: 5, RenewedAgeUs: us}}}}}})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	if w := steady(stalled(200_000), nil); !bytes.Equal(steady(stalled(9_000_000), w), w) {
		t.Error("a log's short wait for room, or a mount's renewal age, writes a document each minute")
	}
	if k := steady(doc(2*ops.StuckWork, 0), written); bytes.Equal(k, written) {
		t.Errorf("a merge stuck two minutes reads as the healthy disk's steady form %s", k)
	}
}

// A wall clock set a year ahead and then stepped back to the right time still has the recorder
// delete files ended before -recorder-keep ago, by the time they were written.
func TestRecorderKeepAfterTheClockStepsBack(t *testing.T) {
	t0 := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	w := &recWriter{dir: t.TempDir(), keep: 5 * time.Hour, bytes: 1 << 30}
	defer w.close()
	if err := w.write(t0.Add(365*24*time.Hour), 0, []byte("x\n")); err != nil {
		t.Fatal(err)
	}
	w.close()
	w = &recWriter{dir: w.dir, keep: 5 * time.Hour, bytes: 1 << 30}
	for i := range 48 {
		if err := w.write(t0.Add(time.Duration(i)*time.Hour), 0, []byte("x\n")); err != nil {
			t.Fatal(err)
		}
	}
	fs, err := recFiles(w.dir, t0.Add(47*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(fs) > 8 {
		t.Fatalf("a 5 h keep holds %d hourly files two days after the step back", len(fs))
	}
}
