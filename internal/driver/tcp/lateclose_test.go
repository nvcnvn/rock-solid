package tcp

import (
	"bytes"
	"slices"
	"testing"

	"go.etcd.io/raft/v3/raftpb"
	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fsclient"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/lease"
	"github.com/nvcnvn/rock-solid/internal/lsm"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/raftshard"
)

const mountGroup, mountSession = 2, 7

// ownedMount is a rig whose first loop runs a mount of volume 1 and whose second leads the data group
// that owns the volume's files, alone.
type ownedMount struct {
	*rig
	a, b *node
	g    *fsclient.Mount
	s    *meta.Shard
	// do is the next pass's work on the mount, unique its last request and replies its answers.
	do      func(ctx *core.Context, out *fsclient.MountOutput)
	unique  uint64
	replies map[uint64][]byte
}

func newOwnedMount(t *testing.T) *ownedMount {
	r := newRig(t, 2, 8<<20)
	o := &ownedMount{rig: r, a: r.nodes[0], b: r.nodes[1], replies: map[uint64][]byte{}}
	st := raftshard.NewStorage()
	if err := st.ApplySnapshot(raftpb.Snapshot{Metadata: raftpb.SnapshotMetadata{Index: 1, Term: 1, ConfState: raftpb.ConfState{Voters: []uint64{1}}}}); err != nil {
		t.Fatal(err)
	}
	const raftTimer, rootToken = 7, 1
	var err error
	if o.s, err = meta.NewShard(meta.Config{Tree: lsm.Config{MaxPiece: 64 << 10}, Raft: raftshard.Config{Group: mountGroup, ID: 1, Storage: st, Timer: raftTimer,
		Holder: lease.NewHolder(lease.DefaultConfig), Grantor: lease.NewGrantor(lease.DefaultConfig, 1, lease.Time{}), Peers: []raftshard.Peer{{ID: 1}}}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(o.s.Close)
	sv := meta.NewServer()
	table := chunkstore.SessionTable{Version: 1, Acked: 1, Next: mountSession + 1, Live: []uint64{mountSession}, Incs: []uint64{1}, Nodes: []uint32{o.a.id.Node}}
	made := false
	o.b.m.hook = func(ctx *core.Context, ev *core.Event, acts []core.Action) ([]core.Action, bool) {
		var out meta.Output
		_, kind, _, _ := meta.Peek(&ev.Msg)
		switch {
		case ev.Kind == core.EvTimer && ev.Timer == goTimer:
			o.s.Start(ctx, &out)
		case ev.Kind == core.EvNetRecv && kind == meta.KindTxn:
			acts = sv.Serve(ctx, ev, o.s, &out, acts)
		case ev.Kind == core.EvNetRecv && kind == meta.KindRead:
			acts = sv.ServeRead(ctx, ev, o.s, acts)
		default:
			o.s.OnEvent(ctx, ev, &out)
		}
		for {
			if !made && o.s.Raft().Leader() == 1 {
				made = true
				fs := meta.FS{Volume: 1}
				if err := fs.Root(&meta.Attr{Mode: meta.ModeDir | 0o755, Nlink: 2}); err != nil {
					t.Fatal(err)
				}
				if err := o.s.Txn(ctx, &fs.Txn, rootToken, &out); err != nil {
					t.Fatal(err)
				}
			}
			if ask := sv.FetchSessions(); ask != 0 {
				sv.SetSessions(&table, ask)
			}
			out.Answers = slices.DeleteFunc(out.Answers, func(a meta.Answer) bool { return a.Token == rootToken })
			acts = sv.Reply(ctx, out.Answers, acts)
			out.Answers = out.Answers[:0]
			acts = append(sv.Free(ctx, o.s, &out, acts), out.Raft.Actions...)
			round := out.Raft.Flush
			if round == 0 {
				return sv.Reply(ctx, out.Answers, acts), true
			}
			acts = sv.Reply(ctx, out.Answers, acts)
			out = meta.Output{}
			o.s.Durable(ctx, round, &out)
		}
	}
	o.g = fsclient.NewMount(fsclient.Config{Volume: 1, Pool: 1, Size: 1 << 30, Mount: 1, SlotLimit: 1 << 20}, 1)
	o.a.m.hook = func(ctx *core.Context, ev *core.Event, acts []core.Action) ([]core.Action, bool) {
		var out fsclient.MountOutput
		if ev.Kind == core.EvPeerLost {
			o.a.m.lost = append(o.a.m.lost, ev.Peer)
		}
		if ev.Kind == core.EvTimer && ev.Timer == goTimer {
			o.do(ctx, &out)
		} else {
			o.g.OnEvent(ctx, ev, &out)
		}
		o.g.Flush(ctx, &out, func(fsclient.Opener) *fsclient.Creds { return &fsclient.Creds{} }, func() {}, func(frame []byte) {
			if h, body, err := fuseproto.DecodeReply(frame); err == nil && h.Unique != 0 {
				if h.Error != 0 {
					t.Logf("request %d answered %d", h.Unique, h.Error)
				}
				o.replies[h.Unique] = append([]byte{byte(-h.Error)}, body...)
			}
		})
		return append(acts, out.Actions...), true
	}
	o.b.fire()
	for range 1000 {
		if made {
			break
		}
		r.retry()
	}
	if !made {
		t.Fatal("the group's one replica never led")
	}
	o.onMount(func(ctx *core.Context, out *fsclient.MountOutput) {
		o.g.SetSessions(&table)
		o.g.SetSession(ctx, mountSession, 1<<40, out)
		plans := []meta.Group{{ID: 1}, {ID: mountGroup, Start: []byte{meta.SpaceCtl + 1}, Voters: []meta.Replica{{ID: 1, Node: o.b.id.Node, Disk: 1}}}}
		o.g.SetMembership(ctx, plans, []meta.DiskAddr{{Disk: 1, At: o.b.id}}, out)
	})
	if !o.g.Ready() {
		t.Fatal("the mount is not ready")
	}
	return o
}

// onMount runs f in a pass of the mount's loop.
func (o *ownedMount) onMount(f func(ctx *core.Context, out *fsclient.MountOutput)) {
	o.do = f
	o.a.fire()
	o.step(1)
}

// send has the mount serve r, as the kernel sends it.
func (o *ownedMount) send(r fuseproto.Request) uint64 {
	o.unique += 2
	r.Unique = o.unique
	o.onMount(func(ctx *core.Context, out *fsclient.MountOutput) {
		if err := o.g.Request(ctx, 1, fuseproto.AppendRequest(nil, &r), out); err != nil {
			o.t.Fatal(err)
		}
	})
	return r.Unique
}

// call is send and the answer: its errno and body.
func (o *ownedMount) call(r fuseproto.Request) (byte, []byte) {
	o.t.Helper()
	u := o.send(r)
	for range 2000 {
		if b, ok := o.replies[u]; ok {
			return b[0], b[1:]
		}
		o.retry()
	}
	o.t.Fatalf("no answer to %+v", r)
	return 0, nil
}

func (o *ownedMount) ok(r fuseproto.Request) []byte {
	o.t.Helper()
	errno, body := o.call(r)
	if errno != 0 {
		o.t.Fatalf("opcode %d answered %d", r.Opcode, errno)
	}
	return body
}

// kept reports whether the owner's shard holds ino's attributes.
func (o *ownedMount) kept(ino uint64) bool {
	key, err := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceFS, Volume: 1, Inode: ino, Tag: meta.InodeAttr})
	if err != nil {
		o.t.Fatal(err)
	}
	var res meta.ScanResult
	if err := o.s.Scan(key, append(bytes.Clone(key), 0), 1, &res); err != nil {
		o.t.Fatal(err)
	}
	return len(res.KVs) == 1
}

// A mount's connection to a file's owner stalls with the file's close on it. The mount gives it up, sends the
// close again on the next one, and its program opens the file again and unlinks it; only then does the owner
// read what the first one carried (issue #423). It was its hello alone, so the file stays while the program
// has it open. With sendUnheard planted the old close lands behind the open, and the owner frees the file.
func TestALateCloseOfAnEarlierConnectionFreesNoFileOpenedSince(t *testing.T) {
	for _, plant := range []bool{false, true} {
		o := newOwnedMount(t)
		o.a.d.sendUnheard = plant
		b := o.ok(fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("f"), Flags: unix.O_RDWR, Mode: uint32(meta.ModeFile | 0o644)})
		e, err := fuseproto.DecodeEntry(b[:128])
		if err != nil {
			t.Fatal(err)
		}
		first, err := fuseproto.DecodeOpen(b[128:])
		if err != nil {
			t.Fatal(err)
		}

		stalled, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
		if err != nil {
			t.Fatal(err)
		}
		if err := unix.SetNonblock(stalled[0], true); err != nil {
			t.Fatal(err)
		}
		dial := o.a.d.cfg.Dial
		o.a.d.cfg.Dial = func(core.NodeID) (int, error) {
			o.a.d.cfg.Dial = dial
			return stalled[0], nil
		}
		for _, c := range o.b.d.conns {
			if c.open && !c.listen {
				if err := unix.Shutdown(c.fd, unix.SHUT_RDWR); err != nil {
					t.Fatal(err)
				}
			}
		}
		o.step(20)
		o.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: e.NodeID, Fh: first.Fh, Flags: unix.O_RDWR})
		for range 100 {
			o.retry()
		}
		old := make([]byte, 64<<10)
		n, err := unix.Read(stalled[1], old)
		if err != nil {
			t.Fatal(err)
		}
		if err := unix.Close(stalled[1]); err != nil {
			t.Fatal(err)
		}

		second, err := fuseproto.DecodeOpen(o.ok(fuseproto.Request{Opcode: fuseproto.OpOpen, NodeID: e.NodeID, Flags: unix.O_RDWR}))
		if err != nil {
			t.Fatal(err)
		}
		o.ok(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte("f")})
		if len(o.a.m.lost) != 2 || !o.kept(e.NodeID) {
			t.Fatalf("planted %v: before the late bytes the mount lost %v, and the owner keeps the file: %v", plant, o.a.m.lost, o.kept(e.NodeID))
		}

		late, err := dialUnix(o.b.path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := unix.Write(late, old[:n]); err != nil {
			t.Fatal(err)
		}
		o.step(20)
		if err := unix.Close(late); err != nil {
			t.Fatal(err)
		}
		for range 100 {
			o.retry()
		}
		if o.kept(e.NodeID) == plant {
			t.Fatalf("planted %v: after %d late bytes the owner keeps the open file: %v", plant, n, !plant)
		}
		if plant {
			continue
		}
		o.ok(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: e.NodeID, Fh: second.Fh, OpFlags: fuseproto.GetattrFh})
		o.ok(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: e.NodeID, Fh: second.Fh, Flags: unix.O_RDWR})
		for range 100 {
			o.retry()
		}
		if o.kept(e.NodeID) {
			t.Fatal("the owner keeps the unlinked file once its last handle closed")
		}
	}
}
