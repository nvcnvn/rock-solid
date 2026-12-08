package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A mount's chunk writes name as their floor the acknowledged version of the newest session table
// its node handed it: the table that tells its lock machine a fenced holder's key is free. The
// chunk client of a session taken later names it too.
func TestAMountsChunkWritesNameItsSessionTablesAcknowledgedVersion(t *testing.T) {
	ctx, g, out, _ := resumedMount(t, plants{})
	g.Settled()
	g.SetSession(ctx, 7, meta.SessionLease, out)
	floor := func() uint64 {
		t.Helper()
		out.Reset()
		g.chunk(ctx, &ChunkCall{File: g.m.file(5), Data: words(1, 0, 64)})
		var u chunkstore.Update
		for _, a := range out.Actions {
			frame, data := chunkstore.Frame(ctx.Pool, &a.Msg)
			if kind, err := chunkstore.Peek(frame); a.Kind == core.ActNetSend && err == nil && kind == chunkstore.KindWrite && chunkstore.DecodeUpdate(frame, data, &u) == nil {
				return u.Floor
			}
		}
		t.Fatal("no chunk write sent")
		return 0
	}
	g.SetSessions(&chunkstore.SessionTable{Version: 5, Acked: 4, Next: 9, Live: []uint64{7}})
	if f := floor(); f != 4 {
		t.Fatalf("a write after a table acknowledging version 4 names floor %d", f)
	}
	g.SetSessions(&chunkstore.SessionTable{Version: 7, Acked: 6, Next: 9, Live: []uint64{7, 8}})
	g.SetSession(ctx, 8, meta.SessionLease, out)
	if f := floor(); f != 6 {
		t.Fatalf("a new session's write after a table acknowledging version 6 names floor %d", f)
	}
}
