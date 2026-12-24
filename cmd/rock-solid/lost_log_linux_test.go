package main

import (
	"bytes"
	"log"
	"os"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/node"
)

func takeLogs(o *node.DeviceOutput) string {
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
func TestTheNodeLogsWhatTheDeviceWaitsForAndGaveUp(t *testing.T) {
	if s := takeLogs(&node.DeviceOutput{Rereading: 99}); strings.Count(s, "\n") != 1 || !strings.Contains(s, "4 KiB block 99 of the device") {
		t.Errorf("a wait logs %q", s)
	}
	s := takeLogs(&node.DeviceOutput{Opened: &meta.OpenedDisk{}, Overwritten: []disklog.LostAt{{LSN: 5, LBA: 40}, {LSN: 6, LBA: 41}}})
	if strings.Count(s, "gave up log record") != 2 || !strings.Contains(s, "record 5") || !strings.Contains(s, "4 KiB block 41 of the device, which may have held it") {
		t.Errorf("two records given up log %q", s)
	}
}
