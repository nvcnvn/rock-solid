package ops

import (
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// Each pool's latency is the slowest member_ack_p99 its disks are reported at, and its throughput
// the sum of its disks' reads and writes, as each disk's own report gives them.
func TestStatusLatencyAndThroughput(t *testing.T) {
	c := newCluster(1)
	c.node(1).Disks[0].MemberAckUs = []Latency{{Disk: 2, Us: 3_000}, {Disk: 3, Us: 9_000}}
	c.node(2).Disks[0].MemberAckUs = []Latency{{Disk: 3, Us: 5_000}, {Disk: 1, Us: 2_000}}
	for n := uint32(1); n <= 3; n++ {
		k := &c.node(n).Disks[0]
		k.ReadPerSec, k.WrittenPerSec = uint64(n)<<20, uint64(n)<<21
	}
	st := c.status()
	for _, d := range st.Disks {
		if k := c.node(d.Node).Disks[0]; d.ReadPerSec != k.ReadPerSec || d.WrittenPerSec != k.WrittenPerSec {
			t.Errorf("disk %d reads %d and writes %d a second in status, its node reports %d and %d", d.Disk, d.ReadPerSec, d.WrittenPerSec, k.ReadPerSec, k.WrittenPerSec)
		}
	}
	want := PoolIO{Pool: 1, AckP99Us: 9_000, ReadPerSec: 6 << 20, WrittenPerSec: 6 << 21}
	if len(st.PoolIO) != 1 || st.PoolIO[0] != want {
		t.Fatalf("pool_io %+v, the disks' reports give %+v", st.PoolIO, want)
	}
}

// A merge step or cleaner job out past StuckWork raises disk_work_stuck on its disk, and so does
// an index over the runs it keeps that long or a log that writes nothing while items wait for room; a job out under the bound, or runs back within them,
// raise nothing.
func TestAStuckMergeOrCleanerIsNamed(t *testing.T) {
	for _, c := range []struct {
		why      string
		job      core.Tick
		runs     uint32
		over     core.Tick
		fires    bool
		stalled  core.Tick
		contains string
	}{
		{"a job out under the bound", StuckWork - 1, 4, 0, false, 0, ""},
		{"a job out past the bound", StuckWork, 4, 0, true, 0, "merge step or cleaner job out with a worker for 1m0s"},
		{"runs over the limit under the bound", 0, 9, StuckWork - 1, false, 0, ""},
		{"runs over the limit past the bound", 0, 9, StuckWork + 30_000_000, true, 0, "9 index runs, over the 6 it keeps, with no merge step for 1m30s"},
		{"a log stalled under the bound", 0, 4, 0, false, StuckLog - 1, ""},
		{"a log stalled past the bound", 0, 4, 0, true, StuckLog, "2 items waiting for room in its log for 30s with nothing written"},
	} {
		cl := newCluster(1)
		k := &cl.node(2).Disks[0]
		k.OldestJobUs, k.IndexRuns, k.IndexRunLimit, k.IndexOverUs = c.job, c.runs, 6, c.over
		k.Space.StalledUs, k.Space.Queued = c.stalled, 2
		st := cl.status()
		if st.Fires("disk_work_stuck") != c.fires {
			t.Errorf("%s: disk_work_stuck fires %v, items %+v", c.why, !c.fires, st.Now)
			continue
		}
		if !c.fires {
			continue
		}
		var d *DiskStatus
		for i := range st.Disks {
			if st.Disks[i].Disk == 2 {
				d = &st.Disks[i]
			}
		}
		if !strings.Contains(st.Now[0].Text, c.contains) || d.State != Degraded || !strings.Contains(strings.Join(d.Concerns, "; "), c.contains) {
			t.Errorf("%s: item %q, disk state %d with %q", c.why, st.Now[0].Text, d.State, d.Concerns)
		}
	}
}

// A PG the leader holds stopped is one whose primary still peers: explain pg names the disk it waits on, as an
// operator with every node up has nothing else to go by.
func TestExplainPGNamesWhatAStoppedPGWaitsOn(t *testing.T) {
	c := newCluster(1)
	c.node(10).Leader.Pools[0].Blocked = []Blocked{{PG: 0, Stopped: true}}
	m := &c.node(1).Members[0]
	m.Active, m.State, m.PeerWaits, m.PeerAsked = false, "peering", []uint32{3}, 8
	st := c.status()
	if s, err := st.Explain("pg", "1.0"); err != nil || !strings.Contains(s, "\nstate    stopped") || !strings.Contains(s, "\npeering  waits on node-3 (disk 3) to answer (asked 8 times)\n") {
		t.Errorf("explain pg: %v\n%s", err, s)
	}
	if d, _ := st.ExplainDoc("pg", "1.0"); !slices.Equal(d.PeeringWaited, []WaitedDisk{{Disk: 3, Node: 3}}) {
		t.Errorf("explain pg -o json's peering wait: %+v", d.PeeringWaited)
	}
}
