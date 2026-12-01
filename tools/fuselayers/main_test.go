package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Two operations of a GETXATTR the mount answers itself and a WRITE it sends to the store on node
// 2's loop 1, the second WRITE in two trips, then a third whose WRITE only ends the window.
const (
	kernelTrace = `# tracer: nop
 fio-1 [003] ...1. 100.000100: fuse_request_send: connection 9 req 2 opcode 22 (FUSE_GETXATTR) len 69
 rock-solid-2 [004] ..... 100.000110: fuse_request_end: connection 9 req 2 len 16 error -61
 fio-1 [003] ...1. 100.000112: fuse_request_send: connection 9 req 4 opcode 16 (FUSE_WRITE) len 4176
 rock-solid-2 [004] ..... 100.000900: fuse_request_end: connection 9 req 4 len 24 error 0
 fio-1 [003] ...1. 100.000920: fuse_request_send: connection 9 req 6 opcode 22 (FUSE_GETXATTR) len 69
 rock-solid-2 [004] ..... 100.000930: fuse_request_end: connection 9 req 6 len 16 error -61
 fio-1 [003] ...1. 100.000932: fuse_request_send: connection 9 req 8 opcode 16 (FUSE_WRITE) len 4176
 rock-solid-2 [004] ..... 100.001700: fuse_request_end: connection 9 req 8 len 24 error 0
 fio-1 [003] ...1. 100.001720: fuse_request_send: connection 9 req 10 opcode 16 (FUSE_WRITE) len 4176
 rock-solid-2 [004] ..... 100.002500: fuse_request_end: connection 9 req 10 len 24 error 0
`
	clientRing = `100000050 0 event pass=1 Timer timer=mpol
100000104 0 event pass=2 Timer timer=frdy
100000115 0 event pass=3 Timer timer=frdy
100000115 0 action pass=3 NetSend peer=2.1 msg=write_reply
100000890 0 event pass=4 NetRecv peer=2.1 msg=write_reply
100000924 0 event pass=5 Timer timer=frdy
100000935 0 event pass=6 Timer timer=frdy
100000935 0 action pass=6 NetSend peer=2.1 msg=write_reply
100000960 0 event pass=6 NetRecv peer=2.1 msg=write_reply
100000970 0 action pass=7 NetSend peer=2.1 msg=write_reply
100001690 0 event pass=7 NetRecv peer=2.1 msg=write_reply
100001725 0 event pass=8 Timer timer=frdy
100001725 0 action pass=8 NetSend peer=2.1 msg=write_reply
100002490 0 event pass=9 NetRecv peer=2.1 msg=write_reply
`
	storeRing = `100000040 1 event pass=1 NetRecv peer=1 msg=write_reply
100000155 1 event pass=2 NetRecv peer=2 msg=write_reply
100000155 1 action pass=2 DiskWrite round=0 io=1 lba=10 len=8192 vec=2
100000155 1 action pass=2 DiskFsync round=0 io=2 linked=1
100000210 1 event pass=3 DiskDone io=1 err=ok
100000855 1 event pass=4 DiskDone io=2 err=ok
100000855 1 action pass=4 NetSend peer=2 msg=write_reply
100000945 1 event pass=5 NetRecv peer=2 msg=write_reply
100000950 1 action pass=5 NetSend peer=2 msg=write_reply
100000975 1 event pass=5 NetRecv peer=2 msg=write_reply
100000975 1 action pass=5 DiskWrite round=0 io=3 lba=12 len=8192 vec=2
100000975 1 action pass=5 DiskFsync round=0 io=4 linked=1
100001655 1 event pass=6 DiskDone io=4 err=ok
100001655 1 action pass=6 NetSend peer=2 msg=write_reply
`
)

func TestEachRequestIsSplitAtTheRingsBoundaries(t *testing.T) {
	dir := t.TempDir()
	write := func(name, s string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	reqs, err := readKernel(write("kernel", kernelTrace))
	if err != nil {
		t.Fatal(err)
	}
	c, err := readRings(write("client", clientRing))
	if err != nil {
		t.Fatal(err)
	}
	s, err := readRings(write("store", storeRing))
	if err != nil {
		t.Fatal(err)
	}
	ts := split(reqs, c[0], s, 2<<32)
	if len(ts) != 4 {
		t.Fatalf("%d requests placed, want 4: %+v", len(ts), ts)
	}
	near := func(a, b float64) bool { return a-b < 0.01 && b-a < 0.01 }
	if g := ts[0]; g.op != "FUSE_GETXATTR" || g.trips != 0 || !near(g.l[inQueue], 4) || !near(g.l[inReply], 6) || !near(g.gap, 2) {
		t.Errorf("the first GETXATTR is %+v, want local with a queue of 4, a reply of 6 and a gap of 2", g)
	}
	want := layers{inQueue: 3, inOut: 40, inDisk: 700, inBack: 35, inReply: 10}
	if w := ts[1]; w.op != "FUSE_WRITE" || w.trips != 1 || !near(w.gap, 20) {
		t.Errorf("the first WRITE is %+v, want one trip and a gap of 20", w)
	} else {
		for j := range numLayers {
			if !near(w.l[j], want[j]) {
				t.Errorf("the first WRITE's %s is %.2f, want %.2f", layerNames[j], w.l[j], want[j])
			}
		}
	}
	want = layers{inQueue: 3, inOut: 15, inStore: 5, inDisk: 680, inBack: 45, inMount: 10, inReply: 10}
	if w := ts[3]; w.trips != 2 || w.l != want {
		t.Errorf("the second WRITE, in two trips and its write's completion unrecorded, is %+v, want %v", w, want)
	}
	var b strings.Builder
	report(&b, ts, len(reqs), "")
	for _, line := range []string{"placed 4 of 5 requests", "one FUSE_WRITE, 820.0 µs from one to the next, over 1 of them (2 requests)", "700.0 µs  85.4%"} {
		if !strings.Contains(b.String(), line) {
			t.Errorf("the report lacks %q:\n%s", line, b.String())
		}
	}
}
