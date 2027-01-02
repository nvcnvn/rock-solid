package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/ops"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// A node's recorder files and its rings' dump are trace lines the checker reads unchanged, under
// the rules `debug check` runs: the files hold a clock line and a persisted record of a device's
// output, both served on the admin port. A lone node takes no table, so the test puts the Adopt in
// the device's output. The rules are about syscalls, which only the dump holds, so over the files
// the check shows they parse.
func TestRecorderLinesParse(t *testing.T) {
	dir := testDir(t)
	c := runCtl(t, dir)
	a := filepath.Join(dir, "rec-dev-a")
	device(t, a, false)
	rec := filepath.Join(t.TempDir(), "recorder")
	p := runNode(t, nodeConfig{Node: 2, Ctls: []voter{{1, local(c.Port)}}, Group: ctlGroup, Listen: local(freeBase(t, 2)), Devices: []string{a},
		Class: "ssd", Recorder: recorderConfig{Dir: rec, Records: 1 << 12, Keep: time.Hour, Bytes: 1 << 30}})
	dev := p.loops[1]
	dev.mail.post(func(*core.Context) {
		dev.dm.dl.Out.Trace = append(dev.dm.dl.Out.Trace, trace.Record{Name: trace.OutAdopt, Fields: [trace.MaxFields]uint64{99}})
	})
	var text []byte
	if !within(60*time.Second, func() bool {
		text = nil
		fs, _ := filepath.Glob(filepath.Join(rec, "*"+traceSuffix))
		for _, f := range fs {
			b, _ := os.ReadFile(f)
			text = append(text, b...)
		}
		return bytes.Contains(text, []byte(" 1 output pass=")) && bytes.Contains(text, []byte(" Adopt epoch=99")) && bytes.Contains(text, []byte(" Clock boot="))
	}) {
		t.Fatalf("the recorder never wrote a clock line and an Adopt:\n%s", text)
	}
	if err := trace.Check(text, daemonRules()...); err != nil {
		t.Fatalf("%v:\n%s", err, text)
	}
	list, err := get(&p.facts, "/recorder")
	var files []recFile
	if err != nil || json.Unmarshal(list, &files) != nil || len(files) == 0 {
		t.Fatalf("GET /recorder: %v %s", err, list)
	}
	i := slices.IndexFunc(files, func(f recFile) bool { return strings.HasSuffix(f.Name, traceSuffix) })
	if i < 0 {
		t.Fatalf("GET /recorder lists no trace file: %s", list)
	}
	if b, err := get(&p.facts, "/recorder/"+files[i].Name); err != nil || !bytes.HasPrefix(text, b[:min(len(b), 40)]) {
		t.Fatalf("GET /recorder/%s: %v %.200s", files[i].Name, err, b)
	}
	if _, err := get(&p.facts, "/recorder/../facts"); err == nil {
		t.Fatal("a path out of the recorder's directory was served")
	}
	dump, err := get(&p.facts, "/rings")
	if err != nil || !bytes.Contains(dump, []byte(" epoll_wait ready=")) {
		t.Fatalf("GET /rings: %v %.200s", err, dump)
	}
	if err := trace.Check(dump, daemonRules()...); err != nil {
		t.Fatal(err)
	}
}

// A loop 0 that runs nothing for 4 s, as in a stopped process or a stuck pass, leaves a clock line
// counting the stall, which debug replay reads as a stall of about that length, even when the
// recorder itself is held up for the whole stall, as a slow disk's sync holds it: here its first
// facts write waits on the facts lock.
func TestRecorderRecordsAStall(t *testing.T) {
	p, read, unlock := heldRecorder(t)
	stalled := make(chan struct{})
	p.loops[0].mail.post(func(*core.Context) { time.Sleep(4 * time.Second); close(stalled) })
	<-stalled
	unlock()
	var sc trace.Scenario
	if _, ok := moving(func() (string, bool) {
		sc = trace.Scenario{}
		err := sc.Add(2, read())
		return fmt.Sprint(sc.Faults), err == nil && slices.ContainsFunc(sc.Faults, func(f trace.Fault) bool {
			return f.Kind == trace.FaultResume && f.Dur >= 2_500_000 && f.Dur <= 4_500_000
		})
	}); !ok {
		t.Fatalf("no stall of about 4 s in %+v:\n%s", sc.Faults, read())
	}
}

// heldRecorder runs a node whose recorder has written its first clock line and is then held in its
// first facts write until unlock, and returns the node and what reads the recorder's trace files.
func heldRecorder(t *testing.T) (p *storageNode, read func() []byte, unlock func()) {
	dir := testDir(t)
	c := runCtl(t, dir)
	a := filepath.Join(dir, "held-dev-a")
	device(t, a, false)
	rec := filepath.Join(t.TempDir(), "recorder")
	p, err := newNode(nodeConfig{Node: 2, Ctls: []voter{{1, local(c.Port)}}, Group: ctlGroup, Listen: local(freeBase(t, 2)), Devices: []string{a},
		Class: "ssd", Admin: "127.0.0.1:0", Recorder: recorderConfig{Dir: rec, Records: 1 << 12, Keep: time.Hour, Bytes: 1 << 30}})
	if err != nil {
		t.Fatal(err)
	}
	p.facts.mu.Lock()
	unlock = sync.OnceFunc(p.facts.mu.Unlock)
	done := make(chan error, 1)
	go func() { done <- p.Run() }()
	t.Cleanup(func() {
		unlock()
		p.Stop()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	read = func() []byte {
		var text []byte
		fs, _ := filepath.Glob(filepath.Join(rec, "*"+traceSuffix))
		for _, f := range fs {
			b, _ := os.ReadFile(f)
			text = append(text, b...)
		}
		return text
	}
	if !within(30*time.Second, func() bool { return bytes.Contains(read(), []byte(" Clock boot=")) }) {
		t.Fatal("the recorder never wrote a clock line")
	}
	return p, read, unlock
}

// The heartbeat times a stall of loop 0 shorter than its tick and one spanning several to within a
// tick, and keeps at most one call of its own queued on a stuck loop 0.
func TestRecorderHeartbeatTimesStalls(t *testing.T) {
	p, _, _ := heldRecorder(t)
	m := &p.loops[0].mail
	measure := func(d time.Duration, during func()) time.Duration {
		time.Sleep(300 * time.Millisecond)
		p.facts.waited0.Store(0)
		stalled := make(chan struct{})
		m.post(func(*core.Context) { time.Sleep(d); close(stalled) })
		if during != nil {
			during()
		}
		<-stalled
		time.Sleep(300 * time.Millisecond)
		return time.Duration(p.facts.waited0.Load())
	}
	if got := measure(50*time.Millisecond, nil); got > 150*time.Millisecond {
		t.Errorf("a 50 ms stall timed as %v", got)
	}
	if got := measure(350*time.Millisecond, nil); got < 200*time.Millisecond || got > 500*time.Millisecond {
		t.Errorf("a 350 ms stall timed as %v", got)
	}
	queued := 0
	if got := measure(2*time.Second, func() {
		m.post(func(*core.Context) {}) // as a device's loop does when it reports
		time.Sleep(1500 * time.Millisecond)
		m.mu.Lock()
		for _, f := range m.fs {
			if strings.Contains(runtime.FuncForPC(reflect.ValueOf(f).Pointer()).Name(), ".beat.") {
				queued++
			}
		}
		m.mu.Unlock()
	}); got < 1800*time.Millisecond || got > 2300*time.Millisecond {
		t.Errorf("a 2 s stall timed as %v", got)
	}
	if queued != 1 {
		t.Errorf("%d calls of the heartbeat queued on a loop 0 stuck for 1.5 s, want one", queued)
	}
}

// A device loop that runs no call for 6 s leaves no stall: of the loops' own stalls only loop 0's
// are timed.
func TestRecorderTimesNoOtherLoopsStall(t *testing.T) {
	dir := testDir(t)
	c := runCtl(t, dir)
	a := filepath.Join(dir, "other-dev-a")
	device(t, a, false)
	rec := filepath.Join(t.TempDir(), "recorder")
	p, err := newNode(nodeConfig{Node: 2, Ctls: []voter{{1, local(c.Port)}}, Group: ctlGroup, Listen: local(freeBase(t, 2)), Devices: []string{a},
		Class: "ssd", Admin: "127.0.0.1:0", Recorder: recorderConfig{Dir: rec, Records: 1 << 12, Keep: time.Hour, Bytes: 1 << 30}})
	if err != nil {
		t.Fatal(err)
	}
	p.loops[1].mail.post(func(*core.Context) { time.Sleep(6 * time.Second) })
	go func() { _, _, _ = p.facts.answer(nil, factsKey{}, p.facts.facts) }()
	if !within(10*time.Second, func() bool { p.facts.mu.Lock(); defer p.facts.mu.Unlock(); return p.facts.flight != nil }) {
		t.Fatal("the facts read never started")
	}
	done := make(chan error, 1)
	go func() { done <- p.Run() }()
	t.Cleanup(func() {
		p.Stop()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	read := func() []byte {
		var text []byte
		fs, _ := filepath.Glob(filepath.Join(rec, "*"+traceSuffix))
		for _, f := range fs {
			b, _ := os.ReadFile(f)
			text = append(text, b...)
		}
		return text
	}
	if !within(30*time.Second, func() bool { return bytes.Contains(read(), []byte(" Clock boot=")) && !p.facts.late[1].Load() }) {
		t.Fatal("no clock line, or loop 1 never ran its call")
	}
	time.Sleep(2 * time.Second)
	var sc trace.Scenario
	if err := sc.Add(2, read()); err != nil || len(sc.Faults) != 0 {
		t.Fatalf("faults %+v, %v:\n%s", sc.Faults, err, read())
	}
}

// A node process stopped for 5 s runs none of its loops, its recorder's writer among them, and
// leaves a clock line that debug replay reads as a stall of at least 2.5 s, timed by the recorder's
// heartbeat. The stop comes as the first clock line shows, while the writer writes that line and the
// first facts.
func TestRecorderRecordsAStoppedProcess(t *testing.T) {
	dir := testDir(t)
	c := runCtl(t, dir)
	a := filepath.Join(dir, "stop-dev-a")
	device(t, a, false)
	rec := filepath.Join(t.TempDir(), "recorder")
	var out output
	node := startNode(t, fmt.Sprintf("-node 2 -ctl 1=%s -group %d -listen %s -device %s -recorder %s", local(c.Port), ctlGroup, local(freeBase(t, 2)), a, rec), &out)
	read := func() []byte {
		var text []byte
		fs, _ := filepath.Glob(filepath.Join(rec, "*"+traceSuffix))
		for _, f := range fs {
			b, _ := os.ReadFile(f)
			text = append(text, b...)
		}
		return text
	}
	for end := time.Now().Add(60 * time.Second); !bytes.Contains(read(), []byte(" Clock boot=")); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("the recorder never wrote a clock line; the node said:\n%s", out.String())
		}
	}
	if err := node.Process.Signal(syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Second)
	if err := node.Process.Signal(syscall.SIGCONT); err != nil {
		t.Fatal(err)
	}
	var sc trace.Scenario
	if _, ok := moving(func() (string, bool) {
		sc = trace.Scenario{}
		err := sc.Add(2, read())
		return fmt.Sprint(sc.Faults), err == nil && slices.ContainsFunc(sc.Faults, func(f trace.Fault) bool {
			return f.Kind == trace.FaultResume && f.Dur >= 2_500_000 && f.Dur <= 5_500_000
		})
	}); !ok {
		t.Fatalf("no stall of about 5 s in %+v:\n%s", sc.Faults, read())
	}
}

// A recorder that cannot make its directory leaves the node running, and its facts name the
// directory, the error and the lines lost, until a write succeeds.
func TestRecorderHealthInFacts(t *testing.T) {
	dir := testDir(t)
	c := runCtl(t, dir)
	a := filepath.Join(dir, "health-dev-a")
	device(t, a, false)
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	rec := filepath.Join(blocker, "recorder")
	p := runNode(t, nodeConfig{Node: 2, Ctls: []voter{{1, local(c.Port)}}, Group: ctlGroup, Listen: local(freeBase(t, 2)), Devices: []string{a},
		Class: "ssd", Recorder: recorderConfig{Dir: rec, Records: 1 << 12, Keep: time.Hour, Bytes: 1 << 30}})
	var f ops.Facts
	if !within(30*time.Second, func() bool {
		b, err := get(&p.facts, "/facts")
		f = ops.Facts{}
		return err == nil && json.Unmarshal(b, &f) == nil && f.Recorder.Error != "" && f.Recorder.LinesLost > 0
	}) {
		t.Fatalf("the facts never said the recorder fails: %+v", f.Recorder)
	}
	if f.Recorder.Dir != rec || !strings.Contains(f.Recorder.Error, "not a directory") {
		t.Fatalf("recorder %+v, want %s and its mkdir error", f.Recorder, rec)
	}
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	if !within(30*time.Second, func() bool {
		b, err := get(&p.facts, "/facts")
		f = ops.Facts{}
		return err == nil && json.Unmarshal(b, &f) == nil && f.Recorder.Error == "" && f.Recorder.LinesLost > 0
	}) {
		t.Fatalf("the facts still say the recorder fails once it can write: %+v", f.Recorder)
	}
}

// GET /rings names a loop that answers after the wait and never reads its dump, which the loop
// writes when it runs the call; under -race a read of it fails the test.
func TestRingsLeaveALateLoopsDump(t *testing.T) {
	dir := testDir(t)
	c := runCtl(t, dir)
	a := filepath.Join(dir, "late-dev-a")
	device(t, a, false)
	p := runNode(t, nodeConfig{Node: 2, Ctls: []voter{{1, local(c.Port)}}, Group: ctlGroup, Listen: local(freeBase(t, 2)), Devices: []string{a},
		Class: "ssd", Recorder: recorderConfig{Records: 1 << 12}})
	p.facts.wait = 100 * time.Millisecond
	p.loops[1].mail.post(func(*core.Context) { time.Sleep(time.Second) })
	w := httptest.NewRecorder()
	p.facts.serveRings(w)
	if got := w.Header().Get("X-Unanswered-Loops"); got != "1" {
		t.Fatalf("X-Unanswered-Loops %q, want the sleeping loop 1", got)
	}
	if !within(10*time.Second, func() bool { return !p.facts.late[1].Load() }) {
		t.Fatal("loop 1 never ran the dump")
	}
}

// A start whose -memory covers its pools, page slabs and heap but not its loops' rings is refused,
// and one that covers them too starts.
func TestMemoryBudgetCountsRings(t *testing.T) {
	limit := debug.SetMemoryLimit(-1)
	t.Cleanup(func() { debug.SetMemoryLimit(limit) })
	dir := t.TempDir()
	start := func(memory int64, records int) error {
		p, err := newNode(nodeConfig{Node: 2, Ctls: []voter{{1, local(1)}}, Group: 1, Listen: local(freeBase(t, 2)), Devices: []string{filepath.Join(dir, "none")},
			Class: "ssd", Memory: memory, Recorder: recorderConfig{Records: records}})
		if err == nil {
			p.close()
		}
		return err
	}
	// Two loops' 64 MiB pools, the device loop's reserves, a device's 64 MiB of page slabs
	// and the 64 MiB heap.
	slabs := 256 + int64((chunkstore.RecoveryReserve(storeConfig())+chunkstore.CleaningReserve(storeConfig()))>>20)
	if err := start(slabs+9, trace.DefaultRecords); err != nil {
		t.Fatalf("the default rings, 8.5 MiB, under a budget 9 MiB past the slabs: %v", err)
	}
	if err := start(slabs+8, trace.DefaultRecords); err == nil || !strings.Contains(err.Error(), "rings") {
		t.Fatalf("the default rings, 8.5 MiB, over a budget 8 MiB past the slabs: %v", err)
	}
	if err := start(slabs+9, 1<<20); err == nil {
		t.Fatal("rings of 64 MiB each started on a budget 9 MiB past the slabs")
	}
}

// The recorder writes the facts at once when the node's session or its hold of the lease changes,
// not at its next minute: a fence and a new session within one minute otherwise leave no snapshot
// between them.
func TestRecorderSnapshotsFactsOnASessionChange(t *testing.T) {
	dir := testDir(t)
	c := runCtl(t, dir)
	a := filepath.Join(dir, "sess-dev-a")
	device(t, a, false)
	rec := filepath.Join(t.TempDir(), "recorder")
	p := runNode(t, nodeConfig{Node: 2, Ctls: []voter{{1, local(c.Port)}}, Group: ctlGroup, Listen: local(freeBase(t, 2)), Devices: []string{a},
		Class: "ssd", Recorder: recorderConfig{Dir: rec, Records: 1 << 12, Keep: time.Hour, Bytes: 1 << 30}})
	snapshots := func() int {
		n := 0
		fs, _ := filepath.Glob(filepath.Join(rec, "*"+factsSuffix))
		for _, f := range fs {
			b, _ := os.ReadFile(f)
			n += bytes.Count(b, []byte("\n"))
		}
		return n
	}
	if !within(30*time.Second, func() bool { return snapshots() > 0 }) {
		t.Fatal("the recorder never wrote the facts")
	}
	was := snapshots()
	p.loops[0].mail.post(func(*core.Context) { p.facts.session = func(*core.Context) uint64 { return 99 } })
	if !within(10*time.Second, func() bool { return snapshots() > was }) {
		t.Fatalf("no facts written within 10 s of a session change: %d snapshots", was)
	}
	fs, _ := filepath.Glob(filepath.Join(rec, "*"+factsSuffix))
	for _, f := range fs {
		b, _ := os.ReadFile(f)
		for l := range bytes.Lines(b) {
			var doc ops.Facts
			if err := json.Unmarshal(l, &doc); err != nil {
				t.Fatal(err)
			}
			if at, err := time.Parse(time.RFC3339Nano, doc.Node.Wall); err != nil || time.Since(at) > time.Minute {
				t.Errorf("a .facts line read at wall %q (%v)", doc.Node.Wall, err)
			}
		}
	}
}

// The recorder reads the node's session on loop 0 and never reads what a late loop 0 writes after
// the wait: under -race a read of it fails the test.
func TestRecorderLeavesALateLoopsSession(t *testing.T) {
	dir := testDir(t)
	c := runCtl(t, dir)
	a := filepath.Join(dir, "late-sess-dev-a")
	device(t, a, false)
	rec := filepath.Join(t.TempDir(), "recorder")
	p := runNode(t, nodeConfig{Node: 2, Ctls: []voter{{1, local(c.Port)}}, Group: ctlGroup, Listen: local(freeBase(t, 2)), Devices: []string{a},
		Class: "ssd", Recorder: recorderConfig{Dir: rec, Records: 1 << 12, Keep: time.Hour, Bytes: 1 << 30}})
	if !within(30*time.Second, func() bool { fs, _ := filepath.Glob(filepath.Join(rec, "*"+factsSuffix)); return len(fs) > 0 }) {
		t.Fatal("the recorder never wrote the facts")
	}
	p.loops[0].mail.post(func(*core.Context) { time.Sleep(partWait + 3*time.Second) })
	if !within(5*time.Second, func() bool { return p.facts.late[0].Load() }) {
		t.Fatal("the recorder never asked loop 0")
	}
	if !within(20*time.Second, func() bool { return !p.facts.late[0].Load() }) {
		t.Fatal("loop 0 never ran the recorder's call")
	}
	time.Sleep(2 * time.Second)
}
