package node

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/meta"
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

// A new drive answers none of its format's I/O any more, from any of its actions on, a trim or a flush included, or an old one
// its recovery's: its node's facts say since when, however long the format or the recovery took before, and count again from
// the next I/O the drive answers.
func TestFactsSayHowLongAStartingDriveAnswersNothing(t *testing.T) {
	const step, hung, few = core.Tick(1_000_000), core.Tick(600_000_000), 4 // a few reads of the recovery that found the drive blank are answered in between
	used := sim.NewDisk(devBlocks)
	first := formatRun(t, used, false, 1)
	first.settle()
	first.pagesBack()
	for _, state := range []string{"formatting", "recovering"} {
		disk := sim.NewDisk(devBlocks)
		if state == "recovering" {
			disk = used
		}
		r, looks := formatRun(t, disk, false, 2), 0
		began := r.ctx.Now
		for r.opened == nil {
			r.ctx.Now += step
			if k := diskFacts(r); k.State == state {
				looks++
				if k.StartUs != r.ctx.Now-began || state == "formatting" && k.StartIdleUs > few*step {
					t.Fatalf("%s for %d us, its last I/O answered %d ago: facts say %d, unanswered for %d", state, r.ctx.Now-began, step, k.StartUs, k.StartIdleUs)
				}
				before := k.StartIdleUs
				r.ctx.Now += hung
				if k = diskFacts(r); k.StartIdleUs != before+hung {
					t.Fatalf("%s, %d actions out, the drive silent for %d us: facts say %d", state, len(r.work), before+hung, k.StartIdleUs)
				}
				r.ctx.Now -= hung
			}
			if !r.step() {
				t.Fatalf("%s ended with the drive not opened", state)
			}
		}
		if k := diskFacts(r); looks == 0 || k.StartUs != 0 || k.StartIdleUs != 0 {
			t.Errorf("%d looks found the drive %s, and once opened it says %d, %d", looks, state, k.StartUs, k.StartIdleUs)
		}
		r.pagesBack()
	}
}

// A node's heartbeat counts the drives of it under format, from the format's start until the drive is reported opened, or
// failed: with no count the control plane would size a pool by the drives that are ready.
func TestTheHeartbeatCountsTheDrivesUnderFormat(t *testing.T) {
	for _, fails := range []bool{false, true} {
		n, r := newRun(t, 1), newDevRun(t, sim.NewDisk(devBlocks))
		take := func() {
			if o, ok := r.out.Clone(); ok {
				n.n.Take(&n.ctx, 7, &o, &n.out)
			}
		}
		if nr := n.report(); nr.Formatting != 0 {
			t.Fatalf("before the start the report counts %d drives under format", nr.Formatting)
		}
		n.n.Formatting(8)
		r.start(1)
		take()
		looks := 0
		for r.opened == nil && !r.failed {
			if diskFacts(r).State == "formatting" {
				if looks++; looks <= 2 {
					if nr := n.report(); nr.Formatting != 2 || len(nr.Opened)+len(nr.Failed) != 0 {
						t.Fatalf("under format, beside another drive that is: the node reports %+v", nr)
					}
				}
				if fails && r.work[0].Kind == core.ActDiskFsync {
					ev := core.Event{Kind: core.EvDiskDone, IO: r.work[0].IO, Err: core.DiskIO}
					r.work = r.work[1:]
					r.onEvent(&ev)
					r.take()
					take()
					continue
				}
			}
			if !r.step() {
				t.Fatal("the format ended with the drive neither opened nor failed")
			}
			take()
		}
		if nr := n.report(); looks == 0 || nr.Formatting != 1 || len(nr.Opened)+len(nr.Failed) != 1 || (len(nr.Failed) == 1) != fails {
			t.Errorf("a failed flush %v: after %d looks at the drive under format the node reports %+v", fails, looks, nr)
		}
		r.pagesBack()
	}
}

// A node's heartbeat names each drive of it that is neither under format, opened nor failed, from its first one on: before its
// format starts nothing else tells the control plane that a new drive is about to join.
func TestTheHeartbeatNamesTheDrivesYetToOpen(t *testing.T) {
	const held = "/dev/b, which is mounted at /mnt"
	n, r := newRun(t, 1), newDevRun(t, sim.NewDisk(devBlocks))
	n.n = New(Config{Node: 4, Release: 1, Ctls: []core.NodeID{ctl}, Group: group, Seed: 1, Devices: []meta.PendingDrive{{Device: 7}, {Device: 8, Held: held}}})
	r.start(1)
	type counts struct {
		Pending            []meta.PendingDrive
		Formatting, Opened int
	}
	was := ""
	for {
		nr, state := n.report(), diskFacts(r).State
		want := counts{Pending: []meta.PendingDrive{{Device: 7}, {Device: 8, Held: held}}}
		switch {
		case r.opened != nil:
			want = counts{Pending: want.Pending[1:], Opened: 1}
		case state == "formatting":
			want = counts{Pending: want.Pending[1:], Formatting: 1}
		}
		if state != was && (!slices.Equal(nr.Pending, want.Pending) || int(nr.Formatting) != want.Formatting || len(nr.Opened) != want.Opened) {
			t.Fatalf("with the drive %s the node reports %+v, want %+v", state, nr, want)
		}
		if was = state; r.opened != nil {
			break
		}
		if !r.step() {
			t.Fatal("the drive never opened")
		}
		if o, ok := r.out.Clone(); ok {
			n.n.Take(&n.ctx, 7, &o, &n.out)
		}
	}
	const by = "/dev/b, which is open in process 9 (dd)"
	if !n.n.HeldBy(8, by) || !slices.Equal(n.report().Pending, []meta.PendingDrive{{Device: 8, Held: by}}) {
		t.Errorf("once its holder was looked for the node reports %+v", n.report().Pending)
	}
	n.n.Take(&n.ctx, 8, &DeviceOutput{Claimed: true}, &n.out)
	if n.n.HeldBy(8, by) || n.n.HeldBy(7, by) {
		t.Error("the node takes a holder of a drive that nothing holds")
	}
	if nr := n.report(); !slices.Equal(nr.Pending, []meta.PendingDrive{{Device: 8}}) {
		t.Errorf("once the held drive is let go of the node reports %+v", nr.Pending)
	}
	n.n.Take(&n.ctx, 8, &DeviceOutput{Claimed: true, Failed: true}, &n.out)
	if nr := n.report(); len(nr.Pending) != 0 || !slices.Equal(nr.Failed, []uint64{8}) {
		t.Errorf("once it failed the node reports %+v", nr)
	}
	r.pagesBack()
}
