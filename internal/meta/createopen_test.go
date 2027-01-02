package meta

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
)

// madeFile is the file the CREATEs of these tests make, in the slot of an owner's file.
const madeFile = 6

var madeAt = Key{Space: SpaceFS, Volume: 1, Inode: madeFile, Tag: InodeAttr}

func (o *owner) madeAt() inodeAt { return inodeAt{o.c.n[o.l].s.group, 1, madeFile} }

// txnFrom is the message of the FS's Txn from s.
func (o *owner) txnFrom(s Sender) core.Event {
	o.fs.Txn.From = s
	return o.msg(func(pool core.BufPool, m *core.Msg) error {
		return EncodeTxn(pool, o.c.n[o.l].s.group, 8, &o.fs.Txn, m)
	})
}

// creates is session 1's CREATE of madeFile, which asks for its open from mount 1.
func (o *owner) creates() core.Event {
	a := Attr{Mode: ModeFile | 0o644, Nlink: 1, AllocEnd: 1}
	o.fs.Req = &Request{Session: 1, Mount: 1, ID: 40, Oldest: 40}
	defer func() { o.fs.Req = nil }()
	if err := o.fs.Create(RootInode, RootInode, []byte("made"), madeFile, &a, nil, 2); err != nil {
		o.t.Fatal(err)
	}
	return o.txnFrom(Sender{Mount: true, Session: 1, Inc: 1, Opens: Opens{Mount: 1, Volume: 1, Inode: madeFile}})
}

// unlinks is a cluster's own unlink of madeFile.
func (o *owner) unlinks() core.Event {
	a := Attr{Mode: ModeFile | 0o644, Nlink: 1, AllocEnd: 1}
	if err := o.fs.Unlink(RootInode, []byte("made"), madeFile, &a, 5); err != nil {
		o.t.Fatal(err)
	}
	return o.txnFrom(Sender{})
}

// answersTo serves evs, settles the group after between, and returns what each is answered.
func (o *owner) answersTo(between func(), evs ...core.Event) []Answer {
	from := o.sv.next
	for i := range evs {
		o.c.call(o.l, func(ctx *core.Context, out *Output) { o.sv.Serve(ctx, &evs[i], o.c.n[o.l].s, out, nil) })
	}
	between()
	o.c.settle()
	var got []Answer
	for tok := from + 1; tok <= o.sv.next; tok++ {
		a, ok := o.c.n[o.l].answers[ServerToken|tok]
		if !ok {
			continue
		}
		ctx := o.c.ctx(o.l)
		for _, act := range o.sv.Reply(&ctx, []Answer{a}, nil) {
			var w Answer
			if err := DecodeAnswer(o.c.n[o.l].pool, &act.Msg, &w); err != nil {
				o.t.Fatal(err)
			}
			got = append(got, w)
		}
	}
	if len(got) != len(evs) {
		o.t.Fatalf("%d of %d Txns were answered", len(got), len(evs))
	}
	return got
}

var bothLive = chunkstore.SessionTable{Version: 1, Acked: 1, Next: 3, Live: []uint64{1, 2}, Incs: []uint64{1, 1}, Nodes: []uint32{3, 4}}

// A CREATE's Txn registers the open it asks for: the answer gives the file's attributes, as an open's would, and
// an unlink leaves the file whole until the mount closes it.
func TestACreateIsRegisteredAsAnOpenByItsTxn(t *testing.T) {
	o := newOwner(t, regPlants{})
	o.table(bothLive)
	got := o.answersTo(func() {}, o.creates())[0]
	var a Attr
	if got.Err != nil || DecodeAttr(got.Result.Opened, &a) != nil || a.Nlink != 1 || a.AllocEnd != 1 || !o.sv.reg.open(o.madeAt()) {
		t.Fatalf("the CREATE was answered %+v with the attributes %+v, its open registered: %v", got, a, o.sv.reg.open(o.madeAt()))
	}
	o.answersTo(func() {}, o.unlinks())
	o.step(func(*core.Context, *Output) {})
	if !o.has(&madeAt) {
		t.Fatal("the file was freed while the mount that made it has it open")
	}
	rd := Read{Start: o.attrKey(madeFile), Limit: 1, Reg: RegRelease, Session: 1, Mount: 1, Inc: 1}
	ev := o.msg(func(pool core.BufPool, m *core.Msg) error { return EncodeRead(pool, o.c.n[o.l].s.group, 7, &rd, m) })
	o.step(func(ctx *core.Context, out *Output) { o.sv.ServeRead(ctx, &ev, o.c.n[o.l].s, nil) })
	if o.has(&madeAt) {
		t.Fatal("the file is there after its last close")
	}
}

// An owner says it registered a CREATE's open only if its registry has it: not that of a file unlinked in the same
// entry, which it may free at once. The planted one says so (neg-create-open-unlinked).
func TestACreateWhoseFileIsUnlinkedBesideItIsNotSaidToBeOpen(t *testing.T) {
	for _, p := range []regPlants{{}, {createUnlinked: true}} {
		o := newOwner(t, p)
		o.table(bothLive)
		got := o.answersTo(func() {}, o.creates(), o.unlinks())
		if got[1].Err != nil || got[1].Result.FailedCheck >= 0 {
			t.Fatalf("the unlink was answered %+v", got[1])
		}
		if said, is := got[0].Result.Opened != nil, o.sv.reg.open(o.madeAt()); is || said != p.createUnlinked {
			t.Errorf("with %+v, the open was said to be registered: %v, and is: %v", p, said, is)
		}
	}
}

// A copy of a CREATE that arrives once the mount closed the file again registers nothing, as nobody would close that
// open. The planted owner registers it (neg-create-open-copy).
func TestALateCopyOfACreateOpensNothing(t *testing.T) {
	for _, p := range []regPlants{{}, {createReplayed: true}} {
		o := newOwner(t, p)
		o.table(bothLive)
		o.answersTo(func() {}, o.creates())
		i := o.sv.reg.index[openKey{o.madeAt(), opener{1, 1}}]
		o.sv.reg.remove(i)
		got := o.answersTo(func() {}, o.creates())[0]
		if !got.Result.Replayed && !p.createReplayed {
			t.Fatalf("the copy was answered %+v", got)
		}
		if said, is := got.Result.Opened != nil, o.sv.reg.open(o.madeAt()); said != p.createReplayed || is != p.createReplayed {
			t.Errorf("with %+v, the copy's open was said to be registered: %v, and is: %v", p, said, is)
		}
	}
}

// A CREATE whose session is fenced, or whose daemon has a successor, by the time its Txn applied registers
// nothing: no close of it will come. The planted owner goes by what it checked as it took the Txn
// (neg-create-open-late).
func TestACreateOfASessionFencedMeanwhileOpensNothing(t *testing.T) {
	fenced, later := bothLive, bothLive
	fenced.Version, fenced.Acked, fenced.Live, fenced.Incs, fenced.Nodes = 2, 2, []uint64{2}, []uint64{1}, []uint32{4}
	later.Version, later.Acked, later.Incs = 2, 2, []uint64{2, 1}
	for _, table := range []chunkstore.SessionTable{fenced, later} {
		for _, p := range []regPlants{{}, {createUnchecked: true}} {
			o := newOwner(t, p)
			o.table(bothLive)
			got := o.answersTo(func() { o.sv.SetSessions(&table, 0) }, o.creates())[0]
			if got.Err != nil || !o.has(&madeAt) {
				t.Fatalf("the CREATE was answered %+v", got)
			}
			if said, is := got.Result.Opened != nil, o.sv.reg.open(o.madeAt()); said != p.createUnchecked || is != p.createUnchecked {
				t.Errorf("with %+v and the table %+v, the open was said to be registered: %v, and is: %v", p, table, said, is)
			}
		}
	}
}

// A new owner in its grace period takes a CREATE and registers no open of it, as it takes none by a Read: the mount
// opens the file by one once the period ended.
func TestACreateInTheGracePeriodOpensByARead(t *testing.T) {
	o := newOwner(t, regPlants{})
	o.table(bothLive)
	o.failover(regPlants{})
	o.sv.SetSessions(&bothLive, 0)
	if got := o.answersTo(func() {}, o.creates())[0]; got.Err != nil || got.Result.FailedCheck >= 0 || got.Result.Opened != nil || o.sv.reg.open(o.madeAt()) {
		t.Fatalf("the CREATE was answered %+v, its open registered: %v", got, o.sv.reg.open(o.madeAt()))
	}
}
