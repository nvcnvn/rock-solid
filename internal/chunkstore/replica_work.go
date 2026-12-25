package chunkstore

import (
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lsm"
	"github.com/nvcnvn/rock-solid/internal/trace"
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

// drain handles what the store answered until it has nothing more to say: the versions it ordered, those durable on its disk and the requests it finished. A rebuild of the store's index ends the interval of every PG this disk leads, as a restart would: the rebuilt index maps what the log holds, versions peering has yet to decide included.
func (r *Replica) drain(ctx *core.Context, out *ReplicaOutput) {
	if r.leftDue {
		r.dropLeft(ctx)
	}
	r.dropGivenUp(ctx)
	r.drainStore(ctx, out)
	r.peerWork(ctx, out)
	r.recoverWork(ctx, out)
	for r.retakeSettled(ctx, out) || len(r.sout.Ordered)+len(r.sout.Logged)+len(r.sout.Replies)+len(r.sout.Bases) > 0 || r.sout.Rebuilt {
		r.drainStore(ctx, out)
		r.peerWork(ctx, out)
		r.recoverWork(ctx, out)
	}
	if x := r.st.Index(); x != nil {
		for _, e := range x.trims {
			out.note(trace.OutTrim, e.Chunk.Hash(), e.Session<<32|e.Incarnation, e.Oldest, 0, 0)
		}
		x.trims = x.trims[:0]
	}
	for _, d := range r.st.rep.done {
		out.note(trace.OutRepaired, d.chunk.Hash(), uint64(d.block), d.version, d.mapped, 0)
	}
	r.st.rep.done = r.st.rep.done[:0]
	r.reportRecovered(false, out)
	r.storeHealth(ctx, out)
	out.Actions = append(out.Actions, r.sout.Actions...)
	r.sout.Actions = r.sout.Actions[:0]
	r.ask(out)
	r.armRetry(ctx, out)
}

// drainStore handles what the store has said so far, which it then forgets but for its actions. A handler may make the store say more, about a write it orders, logs and answers in one call: each kind waits until the kinds before it are handled, so a version's order comes before its failure and its answer.
func (r *Replica) drainStore(ctx *core.Context, out *ReplicaOutput) {
	for o, l, p, b := 0, 0, 0, 0; o < len(r.sout.Ordered) || l < len(r.sout.Logged) || p < len(r.sout.Replies) || b < len(r.sout.Bases); {
		for ; b < len(r.sout.Bases); b++ {
			r.nextID++
			f := baseFetch{BaseFetch: r.sout.Bases[b], rid: core.RequestID(r.nextID)}
			if f.ID == 0 && slices.ContainsFunc(r.bases, func(g baseFetch) bool { return g.ID == 0 && g.LBA == f.LBA }) {
				continue
			}
			if i, ok := r.reqIndex(f.ID); ok {
				f.pg = r.reqs[i].pg
			} else if f.pg, ok = r.pgOf(PoolChunk{f.Pool, f.Chunk}); !ok {
				continue
			}
			r.bases = append(r.bases, f)
			r.askBase(ctx, len(r.bases)-1, out)
		}
		for ; o < len(r.sout.Ordered) && b == len(r.sout.Bases); o++ {
			r.ordered(ctx, r.sout.Ordered[o], out)
		}
		for ; l < len(r.sout.Logged) && b == len(r.sout.Bases) && o == len(r.sout.Ordered); l++ {
			r.logged(ctx, r.sout.Logged[l], out)
		}
		for ; p < len(r.sout.Replies) && b == len(r.sout.Bases) && o == len(r.sout.Ordered) && l == len(r.sout.Logged); p++ {
			r.finished(ctx, r.sout.Replies[p], out)
		}
	}
	if r.sout.Rebuilt {
		r.leftDue = true
		r.run++
		r.joined = r.joined[:0]
		for i := range r.leads {
			r.leads[i].active, r.leads[i].serving, r.leads[i].asking, r.leads[i].peer = false, false, true, nil
		}
		r.recs, r.pager.lists, r.pager.due = r.recs[:0], nil, true
		r.membersAsk(out)
	}
	out.Mail = append(out.Mail, r.sout.Mail...)
	acts := r.sout.Actions
	r.sout.Reset()
	r.sout.Actions = acts
}

// endFailedIntervals ends, as OwnFail does, the interval of each PG with a version the store failed
// that the replica has yet to take, so that no write is ordered in it past the failure.
func (r *Replica) endFailedIntervals() {
	for _, g := range r.sout.Logged {
		if i := r.versionOf(g.ID); g.Err != nil && i >= 0 && !r.vers[i].done {
			if l := r.lead(r.vers[i].u.PG.PG); l >= 0 && r.leads[l].interval == r.vers[i].interval {
				r.leads[l].asking = true
			}
		}
	}
}

// failedInStore reports whether the store failed request id in what it said since the last drain.
func (r *Replica) failedInStore(id uint64) bool {
	return slices.ContainsFunc(r.sout.Logged, func(g Reply) bool { return g.ID == id && g.Err != nil })
}

// commit has the store commit version v. A recovery copy of an interval that ended, or whose PG a split ended, counts from then on, though this
// disk may have named its chunk as lacking in the next interval's peering already, so its answers are numbered anew.
func (r *Replica) commit(ctx *core.Context, v *version) {
	v.commit = true
	r.st.Commit(ctx, v.u.PG.PG.Pool, v.u.Chunk, v.req, &r.sout)
	if _, e := r.table.named(v.u.PG); v.recover && (e == nil || e.Interval != v.interval) && !r.plant.silentAnswer {
		r.pager.answerNo++
	}
}

// failedVer is a version of a chunk a member failed to log, after which it refuses the chunk's later versions in that interval.
type failedVer struct {
	pg      core.PGID
	chunk   core.ChunkID
	version uint64
	// unready is the trace field of the refusal that failed the version, which the later refusals it causes carry.
	unready uint64
}

func (r *Replica) noteFailed(f failedVer) {
	if !slices.ContainsFunc(r.failed, func(g failedVer) bool { return g.pg == f.pg && g.chunk == f.chunk && g.version == f.version }) {
		r.failed = append(r.failed, f)
	}
}

// memberAck is the answer to the write q names, as the store finished it in rp, before a refusal's epoch and interval.
func (r *Replica) memberAck(q *storeReq, rp Reply, fill uint64) Response {
	resp := Response{Kind: KindAck, Status: statusOf(rp.Err), Version: rp.Version, Fill: fill}
	switch {
	case r.plant.ackFailedWrite && rp.Err != nil && r.st.Err() != nil:
		resp.Status, resp.Version = StatusOK, q.version
	case resp.Status == StatusMismatch || resp.Status == StatusDeleted:
		resp.Status = StatusRefused
	}
	return resp
}
