package main

import (
	"bytes"
	"log"
	"os"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore/storetest"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/node"
)

// The operator's guide says `rock-solid inspect` names the record a disk gave up and its block. inspect runs with the node
// stopped, so after the start that gave the record up.
func TestReviewInspectNamesARecordTheNodeGaveUp(t *testing.T) {
	d := storetest.NewSimDiskOf(1, 128<<20)
	r := storetest.NewRig(t, d, storetest.Config())
	for i := range uint32(6) {
		r.OK(r.Write(storetest.Chunk(i+1), 0, storetest.Fill(core.BlockSize, byte(i+1)), 0))
	}
	e, ok := r.S.Index().Lookup(storetest.PoolID, storetest.Chunk(3), 0)
	if !ok || e.Header == 0 {
		t.Fatal("no record of chunk 3")
	}
	d.D.FlipBit(e.Header, 24, 0x10)
	before, err := inspect(image(t, d), uint32(storetest.PoolID))
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("before the node starts: lost_lsn %d, records_given_up %+v", before.LostLSN, before.GaveUp)
	r.Reopen()
	if at := r.S.Overwritten(); len(at) != 1 || at[0].LBA != e.Header {
		t.Fatalf("the start gave up %+v; want block %d", at, e.Header)
	}
	in, err := inspect(image(t, d), uint32(storetest.PoolID))
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("after it: lost_lsn %d, records_given_up %+v", in.LostLSN, in.GaveUp)
	if len(in.GaveUp) != 1 || in.GaveUp[0].Block != uint64(e.Header) {
		t.Errorf("after the start that gave record %d up at block %d, inspect names %+v", r.S.LostLSN(), e.Header, in.GaveUp)
	}
}

func reviewTake(o *node.DeviceOutput) string {
	var b bytes.Buffer
	log.SetOutput(&b)
	defer log.SetOutput(os.Stderr)
	m := &nodeMachine{}
	func() {
		// The lines are written before the node's machine, absent here, takes the output.
		defer func() { _ = recover() }()
		m.take(&core.Context{}, 7, o)
	}()
	return b.String()
}

// Each line of take names the device and block, once per output.
func TestReviewTakeLogsWhatTheDeviceWaitsForAndGaveUp(t *testing.T) {
	if s := reviewTake(&node.DeviceOutput{Rereading: 99}); strings.Count(s, "\n") != 1 || !strings.Contains(s, "block 99") {
		t.Errorf("a wait logs %q", s)
	}
	s := reviewTake(&node.DeviceOutput{Opened: &meta.OpenedDisk{}, Overwritten: []disklog.LostAt{{LSN: 5, LBA: 40}, {LSN: 6, LBA: 41}}})
	if strings.Count(s, "gave up log record") != 2 || !strings.Contains(s, "record 5") || !strings.Contains(s, "block 41") {
		t.Errorf("two records given up log %q", s)
	}
}
