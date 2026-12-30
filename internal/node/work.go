package node

import (
	"slices"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lsm"
)

// Job is a merge step or a cleaner job of a device's store, which Run does off the device's loop
// and Install takes back on it.
type Job struct {
	merge *lsm.Compaction
	clean *chunkstore.CleanJob
}

// Run does the job, reading only the job and, for a cleaner job, its buffers in pool.
func (j Job) Run(pool core.BufPool) {
	if j.merge != nil {
		j.merge.Run()
		return
	}
	j.clean.Run(pool)
}

// Due returns the store's next merge step or cleaner job, false when none is due, and notes it
// out until Install takes it back.
func (d *Device) Due(ctx *core.Context) (Job, bool) {
	if d.st == nil {
		return Job{}, false
	}
	j := Job{merge: d.st.MergeDue()}
	if j.merge == nil {
		if j.clean = d.st.CleanDue(); j.clean == nil {
			return Job{}, false
		}
	}
	d.jobsOut = append(d.jobsOut, jobOut{j, ctx.Now})
	return j, true
}

// jobOut is a job Due handed out and when.
type jobOut struct {
	job Job
	at  core.Tick
}

// oldestJob is the age of the oldest job out, 0 for none.
func (d *Device) oldestJob(ctx *core.Context) core.Tick {
	if len(d.jobsOut) == 0 {
		return 0
	}
	return ctx.Now - min(d.jobsOut[0].at, ctx.Now)
}

// stall is since when a device's log has had items waiting for room and made nothing durable, 0 for not, as the node's heartbeats
// find it: at is the newest durable record then.
type stall struct {
	since core.Tick
	at    uint64
}

// note takes the log at now: whether items wait for room in it, and its newest durable record.
func (s *stall) note(now core.Tick, stalled bool, durable uint64) {
	if !stalled {
		*s = stall{}
	} else if s.since == 0 || s.at != durable {
		*s = stall{since: max(now, 1), at: durable}
	}
}

// noteStall takes the log's stall as a heartbeat finds it.
func (d *Device) noteStall(ctx *core.Context) {
	if d.st != nil && d.st.Log() != nil {
		d.stall.note(ctx.Now, d.st.Log().Stalled(), d.st.Log().DurableLSN())
	}
}

// Install takes back a job Due returned once its Run has finished. A job of a store that has
// failed since is dropped, a cleaner job's buffers left unfreed in the device's pool: a failed
// device takes no more work, and its pool is unmapped whole when the node stops.
func (d *Device) Install(ctx *core.Context, j Job, out *DeviceOutput) {
	d.jobsOut = slices.DeleteFunc(d.jobsOut, func(o jobOut) bool { return o.job == j })
	switch {
	case d.st == nil:
	case d.rep != nil && j.merge != nil:
		// An error is the store's to act on: it rebuilds its index or stops.
		_ = d.rep.InstallMerge(ctx, j.merge, &d.rout)
		d.take(ctx, out)
	case d.rep != nil:
		d.rep.InstallClean(ctx, j.clean, &d.rout)
		d.take(ctx, out)
	case j.merge != nil:
		_ = d.st.InstallMerge(ctx, j.merge, &d.sout)
		d.settle(ctx, nil, out)
	default:
		d.st.InstallClean(ctx, j.clean, &d.sout)
		d.settle(ctx, nil, out)
	}
}
