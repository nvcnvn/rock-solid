package node

import (
	"errors"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// lateAnswer has the filesystem group's leading device start a purger client of the term before
// its own, punch a chunk through it, and drop it, then start its term's client and punch another
// chunk, and hands the device an answer OK to the dropped client's punch, as a primary that was
// slow to answer would send it. It reports an error if a live client took that answer.
func lateAnswer(t *testing.T, p purgePlants) error {
	r := newPurgeRun(t, 0, p)
	if err := r.prepare(); err != nil {
		return err
	}
	dm, a := r.leader()
	if a == nil {
		return errors.New("no leader")
	}
	d, ctx := dm.dl.D, dm.l.Context()
	slot := -1
	for i, m := range d.metas {
		if m == a {
			slot = i
		}
	}
	term := a.Shard().Raft().Term()
	var out DeviceOutput
	punch := func(term uint64, inode uint64) *purgeClient {
		pp := meta.PurgePunch{Token: 1<<62 | inode, Session: chunkstore.PurgerSession(fsGroup), Incarnation: term, Pool: runPool, Volume: 1, Inode: inode}
		pc := d.purgeClient(ctx, slot, &pp)
		d.ph.out.Reset()
		f := chunkstore.File{Pool: pp.Pool, Volume: 1, Inode: core.InodeID(inode)}
		if err := pc.cl.Punch(ctx, pp.Token, f, 0, core.ChunkSize, &d.ph.out); err != nil {
			t.Fatal(err)
		}
		d.purgeOut(ctx, pc, &out)
		return pc
	}
	old := punch(term-1, fileIno(0)).base
	d.dropPurgers(ctx)
	punch(term, fileIno(1))
	for _, ev := range d.ph.local {
		free(ctx, &ev.Msg)
	}
	d.ph.local, d.ph.answered = d.ph.local[:0], false
	ev := core.Event{Kind: core.EvNetRecv, Peer: d.ph.self}
	ev.Msg.Len = uint16(copy(ev.Msg.Body[:], chunkstore.AppendResponse(nil, &chunkstore.Response{Kind: chunkstore.KindReply, ID: old + 1, Status: chunkstore.StatusOK})))
	d.purgeAnswer(ctx, &ev, &out)
	if d.ph.answered {
		return errors.New("the term's client took the answer to the dropped client's punch of another chunk")
	}
	return nil
}

// A late answer to a dropped purger client's punch reaches no other client: each client of the
// device starts its request IDs past every earlier one's, so the answer matches no live request.
func TestALateAnswerToADroppedPurgerClientReachesNoOther(t *testing.T) {
	if err := lateAnswer(t, purgePlants{}); err != nil {
		t.Fatal(err)
	}
	if err := lateAnswer(t, purgePlants{sameIDs: true}); err == nil {
		t.Fatal("sameIDs: the late answer reached no live client")
	}
}
