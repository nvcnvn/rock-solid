package chunkstore

import (
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lsm"
)

// InstallMerge installs a merge step its store's MergeDue returned, as Store.InstallMerge does.
func (r *Replica) InstallMerge(ctx *core.Context, c *lsm.Compaction, out *ReplicaOutput) error {
	err := r.st.InstallMerge(ctx, c, &r.sout)
	r.drain(ctx, out)
	return err
}

// InstallClean takes back a cleaner job its store's CleanDue returned, as Store.InstallClean does.
func (r *Replica) InstallClean(ctx *core.Context, j *CleanJob, out *ReplicaOutput) {
	r.st.InstallClean(ctx, j, &r.sout)
	r.drain(ctx, out)
}
