package meta

import (
	"bytes"
	"errors"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// exportStep sends step r to replica i of c and returns its answer, copied out of the pool.
func exportStep(t *testing.T, c *group, i int, r ExportRead) ExportAnswer {
	t.Helper()
	ctx := c.ctx(i)
	ev := core.Event{Kind: core.EvNetRecv, Peer: core.NodeID{Node: 9}}
	if err := EncodeExportRead(ctx.Pool, dataGroup, 7, &r, &ev.Msg); err != nil {
		t.Fatal(err)
	}
	acts := NewServer().ServeExport(&ctx, &ev, c.n[i].s, nil)
	if len(acts) != 1 {
		t.Fatalf("%d actions", len(acts))
	}
	var a ExportAnswer
	if err := DecodeExportAnswer(ctx.Pool, &acts[0].Msg, &a); err != nil {
		t.Fatal(err)
	}
	for j := range a.KVs {
		a.KVs[j] = KV{Key: bytes.Clone(a.KVs[j].Key), Value: bytes.Clone(a.KVs[j].Value)}
	}
	if acts[0].Msg.Buf != core.NoBuf {
		ctx.Pool.Free(acts[0].Msg.Buf)
	}
	return a
}

func exportKey(i int) []byte { return attr(1, 2, uint64(i+1)) }

func TestExportReadsOneIndexAcrossWrites(t *testing.T) {
	c := newGroup(t, 3, false)
	c.renewLeases()
	l := c.elect()
	c.heartbeat()
	const keys = 400
	for i := 0; i < keys; i += 50 {
		var tx Txn
		for j := i; j < i+50; j++ {
			tx.Ops = append(tx.Ops, Put(exportKey(j), bytes.Repeat([]byte{byte(j)}, MaxValue)))
		}
		c.txn(l, tx, uint64(1+i))
	}
	c.settle()
	if f := (l + 1) % 3; !errors.As(exportStep(t, c, f, ExportRead{View: 5}).Err, new(NotLeader)) {
		t.Fatal("a follower opened an export's view")
	}
	a := exportStep(t, c, l, ExportRead{View: 5})
	index := c.n[l].s.State().Applied()
	if a.Err != nil || a.Index != index || !a.More || len(a.KVs) == 0 || len(a.KVs) == keys {
		t.Fatalf("first step: index %d (applied %d), %d pairs, more %v, %v", a.Index, index, len(a.KVs), a.More, a.Err)
	}
	got := a.KVs
	c.txn(l, Txn{Ops: []Op{Put(exportKey(0), b("new")), Delete(exportKey(keys - 1)), Put(exportKey(keys), b("late"))}}, 999)
	c.settle()
	for a.More {
		a = exportStep(t, c, l, ExportRead{View: 5, Start: append(bytes.Clone(got[len(got)-1].Key), 0)})
		if a.Err != nil || a.Gone || a.Index != index {
			t.Fatalf("step: index %d, want %d, gone %v, %v", a.Index, index, a.Gone, a.Err)
		}
		got = append(got, a.KVs...)
	}
	if len(got) != keys {
		t.Fatalf("%d pairs, want the %d at index %d", len(got), keys, index)
	}
	for i, kv := range got {
		if !bytes.Equal(kv.Key, exportKey(i)) || !bytes.Equal(kv.Value, bytes.Repeat([]byte{byte(i)}, MaxValue)) {
			t.Fatalf("pair %d is %x=%.8x…, not as of index %d", i, kv.Key, kv.Value, index)
		}
	}
	if a := exportStep(t, c, l, ExportRead{View: 5, Start: exportKey(1)}); !a.Gone {
		t.Fatalf("a step past the view's last: %+v, want Gone", a)
	}
}

func TestExportViewsExpireAndAreBounded(t *testing.T) {
	c := newGroup(t, 3, false)
	c.renewLeases()
	l := c.elect()
	c.heartbeat()
	c.txn(l, Txn{Ops: []Op{Put(exportKey(0), make([]byte, MaxValue)), Put(exportKey(1), make([]byte, MaxValue))}}, 1)
	c.settle()
	st := c.n[l].s.State()
	for v := range uint64(MaxExportViews) {
		// A view whose step read everything closes, so keep each open with a step that stops short.
		st.views = append(st.views, exportView{id: 100 + v, read: c.now, view: st.tree.View()})
	}
	if a := exportStep(t, c, l, ExportRead{View: 5}); !errors.Is(a.Err, ErrOverloaded) {
		t.Fatalf("a view past MaxExportViews: %v, want ErrOverloaded", a.Err)
	}
	c.now += ExportIdle + 1
	c.heartbeat()
	if len(st.views) != 0 {
		t.Fatalf("%d views open past ExportIdle", len(st.views))
	}
	if a := exportStep(t, c, l, ExportRead{View: 100, Start: exportKey(1)}); !a.Gone {
		t.Fatalf("a step of an expired view: %+v, want Gone", a)
	}
}

// An export step or answer that decodes encodes back to the same message body.
func FuzzExportWire(f *testing.F) {
	pool := core.NewPool([][]byte{make([]byte, 1<<20)}, 0)
	var msg core.Msg
	_ = EncodeExportRead(pool, 3, 4, &ExportRead{View: 5, Start: b("\x03abc")}, &msg)
	f.Add(true, bytes.Clone(msg.Inline()))
	_ = EncodeExportAnswer(pool, 3, &ExportAnswer{Token: 4, Index: 9, KVs: []KV{{Key: b("\x03a"), Value: b("v")}}, More: true}, &msg)
	f.Add(false, bytes.Clone(msg.Inline()))
	_ = EncodeExportAnswer(pool, 3, &ExportAnswer{Token: 4, Err: NotLeader{Group: 3, Leader: 2, Node: 1, Term: 8}}, &msg)
	f.Add(false, bytes.Clone(msg.Inline()))
	f.Fuzz(func(t *testing.T, read bool, data []byte) {
		if len(data) > core.MaxInlineMsg {
			return
		}
		var in core.Msg
		in.Len, in.Buf = uint16(copy(in.Body[:], data)), core.NoBuf
		group, _, token, _ := Peek(&in)
		var out core.Msg
		if read {
			var r ExportRead
			if DecodeExportRead(pool, &in, &r) != nil {
				return
			}
			if err := EncodeExportRead(pool, group, token, &r, &out); err != nil {
				t.Fatal(err)
			}
		} else {
			var a ExportAnswer
			if DecodeExportAnswer(pool, &in, &a) != nil {
				return
			}
			if err := EncodeExportAnswer(pool, group, &a, &out); err != nil {
				t.Fatal(err)
			}
		}
		if out.Buf != core.NoBuf {
			pool.Free(out.Buf)
			return
		}
		if !bytes.Equal(out.Inline(), data) {
			t.Fatalf("%x decodes and encodes to %x", data, out.Inline())
		}
	})
}

