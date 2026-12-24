package ops

import (
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// startingDrive is a device in state, recovering or formatting, for long, that left I/O of it unanswered for idle.
func startingDrive(state string, long, idle core.Tick) Disk {
	return Disk{Loop: 2, Path: "/dev/disk/by-id/nvme-new", Device: 9, State: state, StartUs: long, StartIdleUs: idle}
}

// A drive under format is named with its path and for how long, a note that leaves the cluster Healthy; one whose recovery or
// format waits a minute for the drive is a finding; a long recovery that still moves is neither.
func TestStatusNamesADriveThatFormatsOrStartsNoMore(t *testing.T) {
	const hour = core.Tick(3_600_000_000)
	for _, x := range []struct {
		d    Disk
		rule string
		text string
	}{
		{startingDrive("formatting", hour, startStuck-1), "drive_formatting", "node-1 has been formatting drive /dev/disk/by-id/nvme-new for 1h0m0s; "},
		{startingDrive("formatting", hour, startStuck), "drive_start_stuck", "node-1 has been formatting drive /dev/disk/by-id/nvme-new for 1h0m0s, its I/O unanswered for 1m0s"},
		{startingDrive("recovering", hour, startStuck), "drive_start_stuck", "node-1 has been recovering drive /dev/disk/by-id/nvme-new for 1h0m0s, its I/O unanswered for 1m0s"},
		{startingDrive("recovering", hour, startStuck-1), "", ""},
	} {
		c := newCluster(1)
		c.node(1).Disks = append(c.node(1).Disks, x.d)
		st := c.status()
		if x.rule == "" {
			if len(st.Now) != 0 || st.State != Healthy {
				t.Errorf("a recovery that moves: state %v, items %+v", st.State, st.Now)
			}
			continue
		}
		if len(st.Now) != 1 || st.Now[0].Rule != x.rule || !strings.HasPrefix(st.Now[0].Text, x.text) || (st.State == Healthy) != (x.rule == "drive_formatting") {
			t.Errorf("%s, unanswered for %v: state %v, items %+v, want %s: %s", x.d.State, us(x.d.StartIdleUs), st.State, st.Now, x.rule, x.text)
		}
	}
}
