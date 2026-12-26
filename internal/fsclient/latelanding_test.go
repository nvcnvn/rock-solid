package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// What a call's Txn that lands late meets at the store, as Changed and MovedCtime of models/recall/trace_recall.tla have it: a truncate down or
// a utimes compares every attribute, so any change refuses it, and a call that grows the file all but the mtime, so a commit inside the size alone
// lets it land.
func TestACallThatLandsLateIsRefusedAfterWhatItCompares(t *testing.T) {
	const size = 128
	setattr := func(valid uint32, size uint64) fuseproto.Request {
		return fuseproto.Request{Opcode: fuseproto.OpSetattr, Setattr: fuseproto.Setattr{Valid: valid, Size: size, Mtime: 5}}
	}
	sets := func(q fuseproto.Request) func(*mount, uint64, uint64) {
		return func(o *mount, ino, _ uint64) {
			q.NodeID = ino
			o.ok(o.send(q))
		}
	}
	commits := func(at uint64) func(*mount, uint64, uint64) {
		return func(o *mount, ino, fh uint64) {
			o.ok(o.write(ino, fh, at, pattern(8)))
			o.ok(o.sync(fuseproto.OpFsync, ino, fh))
		}
	}
	changes := map[string]func(o *mount, ino, fh uint64){
		"a commit inside the size":  commits(0),
		"a commit past the size":    commits(size),
		"a truncate to the size":    sets(setattr(fuseproto.AttrSize, size)),
		"a truncate below the size": sets(setattr(fuseproto.AttrSize, 64)),
		"a utimes":                  sets(setattr(fuseproto.AttrMtime, 0)),
		"a settle": func(o *mount, ino, _ uint64) {
			f, a := meta.FS{Volume: vol}, o.attr(ino)
			if err := f.Settle(ino, &a, a.Ctime+1); err != nil {
				t.Fatal(err)
			}
			if r := o.apply(&f.Txn); r.FailedCheck != -1 {
				t.Fatal(r)
			}
			o.purgeEnds(ino)
		},
	}
	for call, tc := range map[string]struct {
		q fuseproto.Request
		// past is where the node wrote before the call, which stores that write's size too; grows is a call that lands over a commit inside the size.
		past  uint64
		grows bool
	}{
		"a truncate down":                     {q: setattr(fuseproto.AttrSize, 64)},
		"a truncate up":                       {q: setattr(fuseproto.AttrSize, 192), grows: true},
		"a fallocate":                         {q: fuseproto.Request{Opcode: fuseproto.OpFallocate, Length: 192}, grows: true},
		"a utimes":                            {q: setattr(fuseproto.AttrMtime, 0)},
		"a utimes over a write":               {q: setattr(fuseproto.AttrMtime, 0), past: 8},
		"a utimes over a write past the size": {q: setattr(fuseproto.AttrMtimeNow, 0), past: size, grows: true},
	} {
		for change, does := range changes {
			t.Run(call+"/"+change, func(t *testing.T) {
				h := newMount(t, Config{})
				ino, fh := h.create(meta.RootInode, "f")
				h.ok(h.write(ino, fh, 0, pattern(size)))
				h.ok(h.sync(fuseproto.OpFsync, ino, fh))
				o := otherNode(h)
				o.entry(o.lookup(meta.RootInode, "f"))
				ofh := o.open(ino).Fh
				if tc.past != 0 {
					h.ok(h.write(ino, fh, tc.past, pattern(64)))
				}
				h.held = true
				q := tc.q
				q.NodeID, q.Fh = ino, fh
				h.send(q)
				s := h.nextTxn()
				does(o, ino, ofh)
				o.purgeNow(ino)
				if got, want := h.apply(s.Txn).FailedCheck < 0, tc.grows && change == "a commit inside the size"; got != want {
					t.Errorf("landed %t, want %t", got, want)
				}
			})
		}
	}
}
