package node

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/ops"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// formatRun starts a device on disk, blank, whose store trims its segments at format unless noTrim, as one that is a file does.
func formatRun(t *testing.T, disk *sim.Disk, noTrim bool, seed uint64) *devRun {
	r := newDevRun(t, disk)
	r.tune = func(c *chunkstore.Config) { c.Log.NoTrim = noTrim }
	r.start(seed)
	return r
}

// formatSteps is the numbers of disk actions to stop a start on a blank disk after: each one up to the end of its format,
// but of the trims, which are alike, only the first and last few.
func formatSteps(t *testing.T, noTrim bool) []int {
	const few = 12
	r, n := formatRun(t, sim.NewDisk(devBlocks), noTrim, 1), 0
	for r.step() {
		n++
	}
	r.pagesBack()
	var ks []int
	for k := 0; k <= n; k++ {
		if k <= few || k >= n-few {
			ks = append(ks, k)
		}
	}
	return ks
}

func diskFacts(r *devRun) ops.Disk {
	var f ops.Facts
	r.d.Facts(&r.ctx, &f)
	return f.Disks[0]
}

// A node dies while it formats a new drive, after any of the format's disk actions, whether the drive kept what it had not
// flushed or lost it, and starts again: the control plane, told of each drive reported opened, records one disk, up under the
// log the drive then holds.
func TestACrashDuringAFormatLeavesOneDiskRecorded(t *testing.T) {
	for _, noTrim := range []bool{false, true} {
		for _, kept := range []bool{false, true} {
			for _, k := range formatSteps(t, noTrim) {
				var rec chunkstore.DiskRecord
				disk := sim.NewDisk(devBlocks)
				tell := func(r *devRun) {
					if r.opened == nil {
						return
					}
					if _, err := rec.Report(2, r.opened.Device, r.opened.Log, r.opened.Class); err != nil {
						t.Fatal(err)
					}
				}
				first := formatRun(t, disk, noTrim, 1)
				for i := 0; i < k && first.step(); i++ {
				}
				tell(first)
				disk.Crash(func(int, core.LBA) bool { return kept })
				again := formatRun(t, disk, noTrim, 2)
				again.settle()
				tell(again)
				if again.opened == nil || again.failed {
					t.Fatalf("no trims %v, unflushed writes kept %v, a crash after %d disk actions: the next start opened %+v, failed %v", noTrim, kept, k, again.opened, again.failed)
				}
				if ds := rec.Disks(); len(ds) != 1 || !ds[0].Up || ds[0].Log != again.opened.Log {
					t.Errorf("no trims %v, unflushed writes kept %v, a crash after %d disk actions: %d disks recorded, want 1: %+v", noTrim, kept, k, len(ds), ds)
				}
				again.pagesBack()
			}
		}
	}
}

// A drive under format is formatting in its node's facts, with no store phase, and is not reported opened; the last flush of
// its format done, with nothing else to come, it is reported opened.
func TestADriveIsReportedOpenedOnceItsFormatIsFlushed(t *testing.T) {
	for _, noTrim := range []bool{false, true} {
		disk := sim.NewDisk(devBlocks)
		r, formatting := formatRun(t, disk, noTrim, 1), 0
		for r.opened == nil {
			if k := diskFacts(r); k.State == "formatting" {
				if formatting++; k.Store != "" || k.Error != "" || k.HeldData != "" {
					t.Fatalf("no trims %v: a drive under format says %+v", noTrim, k)
				}
			}
			if !r.step() {
				t.Fatalf("no trims %v: the format ended and the drive was not reported opened", noTrim)
			}
		}
		g, err := disklog.GeometryFor(devBlocks * core.BlockSize)
		if err != nil {
			t.Fatal(err)
		}
		for _, at := range []core.LBA{0, g.SuperblockCopyLBA()} {
			if sb, err := disklog.DecodeSuperblock(disk.Durable(at)); err != nil || sb.LogID != r.opened.Log {
				t.Errorf("no trims %v: the drive is reported opened under log %#x, and block %d durably holds %+v, %v", noTrim, r.opened.Log, at, sb, err)
			}
		}
		if k := diskFacts(r); formatting == 0 || k.State != "open" || k.Store != "serving" {
			t.Errorf("no trims %v: %d looks found the drive formatting, and once opened it says %+v", noTrim, formatting, k)
		}
		r.pagesBack()
	}
}

// A blank drive that fails any one write or flush of its format is reported failed, never opened, holding no rock-solid data.
func TestADriveThatFailsDuringItsFormatIsNeverOpened(t *testing.T) {
	for _, noTrim := range []bool{false, true} {
		failed := 0
		for _, k := range formatSteps(t, noTrim) {
			disk := sim.NewDisk(devBlocks)
			r := formatRun(t, disk, noTrim, 1)
			for i := 0; i < k && r.step(); i++ {
			}
			if diskFacts(r).State != "formatting" || r.work[0].Kind != core.ActDiskWrite && r.work[0].Kind != core.ActDiskFsync {
				continue
			}
			failed++
			ev := core.Event{Kind: core.EvDiskDone, IO: r.work[0].IO, Err: core.DiskIO}
			r.work = r.work[1:]
			r.onEvent(&ev)
			r.take()
			r.settle()
			if f := diskFacts(r); r.opened != nil || !r.failed || r.d.Store() != nil || f.State != "failed" || f.HeldData != "no" {
				t.Errorf("no trims %v, the action after %d failed: opened %+v, failed %v, facts %+v", noTrim, k, r.opened, r.failed, f)
			}
			r.pagesBack()
		}
		if failed < 4 {
			t.Errorf("no trims %v: only %d writes and flushes of a format failed", noTrim, failed)
		}
	}
}
