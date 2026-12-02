package node

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/chunkstore/storetest"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A device's loop keeps what the node hands it before its first membership, the voter the node
// last moved to and the newest placement table and delta, and its Device starts with them.
func TestADeviceStartsWithWhatTheNodeHandedItBefore(t *testing.T) {
	ctx := core.Context{Now: 1, Raw: 1, Pool: sim.NewPool(16<<20, 0)}
	dl := DeviceLoop{Cfg: DeviceConfig{Device: 7, Blocks: devBlocks, Store: storetest.Config(), Seed: 1, Group: group, Ctl: ctl}}
	at := core.NodeID{Node: 9}
	for _, o := range []Output{{Moved: true, Ctl: at}, {Table: &chunkstore.Table{Epoch: 4}}, {Table: &chunkstore.Table{Epoch: 3}}, {Delta: &chunkstore.Delta{Epoch: 5}}} {
		if dl.Take(&ctx, &o) {
			t.Fatalf("%+v started the device before a membership", o)
		}
	}
	if !dl.Take(&ctx, &Output{Member: true}) {
		t.Fatal("the first membership did not start the device")
	}
	if d := dl.D; d.auth != at || d.table.Epoch != 4 || d.dropped != 5 {
		t.Fatalf("the device started reporting to %+v on epoch %d, a delta of epoch %d dropped", d.auth, d.table.Epoch, d.dropped)
	}
}

// A device's loop answers a Txn or Read that comes before its Device starts NotLeader naming no
// leader, as a server with no replica of the group does: the router has no timeout, so one left
// unanswered would wait as long as the connection lasts.
func TestADeviceLoopAnswersWhatComesBeforeItsDeviceStarts(t *testing.T) {
	pool := sim.NewPool(1<<20, 0)
	ctx := core.Context{Now: 1, Raw: 1, Pool: pool}
	var dl DeviceLoop
	peer := core.NodeID{Node: 4}
	txn, rd := core.Event{Kind: core.EvNetRecv, Peer: peer}, core.Event{Kind: core.EvNetRecv, Peer: peer}
	if err := meta.EncodeTxn(pool, 20, 3, &meta.Txn{Ops: []meta.Op{meta.Put([]byte("k"), []byte("v"))}}, &txn.Msg); err != nil {
		t.Fatal(err)
	}
	if err := meta.EncodeRead(pool, 20, 4, &meta.Read{Start: []byte("k"), Limit: 1}, &rd.Msg); err != nil {
		t.Fatal(err)
	}
	dl.OnEvent(&ctx, &txn)
	dl.OnEvent(&ctx, &rd)
	var a meta.Answer
	var ra meta.ReadAnswer
	want := meta.NotLeader{Group: 20}
	if acts := dl.Out.Actions; len(acts) != 2 || acts[0].Peer != peer || acts[1].Peer != peer ||
		meta.DecodeAnswer(pool, &acts[0].Msg, &a) != nil || a.Token != 3 || a.Err != want ||
		meta.DecodeReadAnswer(pool, &acts[1].Msg, &ra) != nil || ra.Token != 4 || ra.Err != want {
		t.Fatalf("answered %+v: %+v, %+v", acts, a, ra)
	}
}
