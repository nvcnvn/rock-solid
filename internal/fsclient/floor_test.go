package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A mount's chunk writes and reads name as their floor the acknowledged version of the newest session table
// its node handed it: the table that tells its lock machine a fenced holder's key is free. The
// chunk client of a session taken later names it too, and a lock floor its lock machine read raises it.
func TestAMountsChunkWritesAndReadsNameItsSessionTablesAcknowledgedVersion(t *testing.T) {
	ctx, g, out, _ := resumedMount(t, plants{})
	g.Settled()
	g.SetSession(ctx, 7, meta.SessionLease, out)
	floor := func(read bool) uint64 {
		t.Helper()
		out.Reset()
		if read {
			g.chunk(ctx, &ChunkCall{Read: true, File: g.m.file(5), N: 64})
		} else {
			g.chunk(ctx, &ChunkCall{File: g.m.file(5), Data: words(1, 0, 64)})
		}
		var u chunkstore.Update
		var rd chunkstore.Read
		for _, a := range out.Actions {
			frame, data := chunkstore.Frame(ctx.Pool, &a.Msg)
			kind, err := chunkstore.Peek(frame)
			switch {
			case a.Kind != core.ActNetSend || err != nil:
			case !read && kind == chunkstore.KindWrite && chunkstore.DecodeUpdate(frame, data, &u) == nil:
				return u.Floor
			case read && kind == chunkstore.KindRead && chunkstore.DecodeRead(frame, data, &rd) == nil:
				return rd.Floor
			}
		}
		t.Fatalf("no chunk write or read (%v) sent", read)
		return 0
	}
	g.SetSessions(&chunkstore.SessionTable{Version: 5, Acked: 4, Next: 9, Live: []uint64{7}})
	for _, read := range []bool{false, true} {
		if f := floor(read); f != 4 {
			t.Fatalf("a write or read (%v) after a table acknowledging version 4 names floor %d", read, f)
		}
	}
	g.SetSessions(&chunkstore.SessionTable{Version: 7, Acked: 6, Next: 9, Live: []uint64{7, 8}})
	g.SetSession(ctx, 8, meta.SessionLease, out)
	for _, read := range []bool{false, true} {
		if f := floor(read); f != 6 {
			t.Fatalf("a new session's write or read (%v) after a table acknowledging version 6 names floor %d", read, f)
		}
	}
	g.feed(ctx, func(*Output) { g.m.floor = 8 })
	for _, read := range []bool{false, true} {
		if f := floor(read); f != 8 {
			t.Fatalf("a write or read (%v) after a lock read floor 8 names floor %d", read, f)
		}
	}
}
