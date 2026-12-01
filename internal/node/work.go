package node

import (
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

// Due returns the store's next merge step or cleaner job, false when none is due.
func (d *Device) Due() (Job, bool) {
	if d.st == nil {
		return Job{}, false
	}
	if c := d.st.MergeDue(); c != nil {
		return Job{merge: c}, true
	}
	if j := d.st.CleanDue(); j != nil {
		return Job{clean: j}, true
	}
	return Job{}, false
}

// Install takes back a job Due returned once its Run has finished. A job of a store that has
// failed since is dropped, a cleaner job's buffers left unfreed in the device's pool: a failed
// device takes no more work, and its pool is unmapped whole when the node stops.
func (d *Device) Install(ctx *core.Context, j Job, out *DeviceOutput) {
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
