package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// A node's recorder files and its rings' dump are trace lines the checker reads unchanged, under
// the rules `debug check` runs: the files hold a clock line and a persisted record a device's loop
// noted, both served on the admin port. A lone node takes no table, so the test notes the Adopt.
func TestRecorderLinesParse(t *testing.T) {
	dir := testDir(t)
	c := runCtl(t, dir)
	a := filepath.Join(dir, "rec-dev-a")
	device(t, a, false)
	rec := filepath.Join(t.TempDir(), "recorder")
	p := runNode(t, nodeConfig{Node: 2, Ctls: []voter{{1, local(c.Port)}}, Group: ctlGroup, Listen: local(freeBase(t, 2)), Devices: []string{a},
		Class: "ssd", Pool: 1, Recorder: recorderConfig{Dir: rec, Records: 1 << 12, Keep: time.Hour, Bytes: 1 << 30}})
	dev := p.loops[1]
	dev.mail.post(func(*core.Context) {
		dev.l.Note(trace.Record{Name: trace.OutAdopt, Fields: [trace.MaxFields]uint64{99}})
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

// A start whose -memory covers its pools, page slabs and heap but not its loops' rings is refused,
// and one that covers them too starts.
func TestMemoryBudgetCountsRings(t *testing.T) {
	dir := t.TempDir()
	start := func(memory int64, records int) error {
		p, err := newNode(nodeConfig{Node: 2, Ctls: []voter{{1, local(1)}}, Group: 1, Listen: local(freeBase(t, 2)), Devices: []string{filepath.Join(dir, "none")},
			Class: "ssd", Pool: 1, Memory: memory, Recorder: recorderConfig{Records: records}})
		if err == nil {
			p.close()
		}
		return err
	}
	// Two loops' 64 MiB pools, a device's 64 MiB of page slabs and the 64 MiB heap.
	const slabs = 256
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
