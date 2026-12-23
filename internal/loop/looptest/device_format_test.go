package looptest

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// Three storage nodes on release 2 write level 1's entry format until the membership their node hands them carries
// level 2, and the new format from then on: a level the device never passed on would hold the group at the old one
// for ever after a finalize.
func TestADeviceHandsItsShardsTheFormatLevel(t *testing.T) {
	trioRelease = 2
	defer func() { trioRelease = 0 }()
	tr := newMetaTrio(t)
	l := tr.leader()
	tr.run(10_000_000)
	token := uint64(0)
	format := func() byte {
		token++
		tr.post(l, func(pool core.BufPool, msg *core.Msg) error {
			return meta.EncodeTxn(pool, trioGroup, token, &meta.Txn{Ops: []meta.Op{meta.Put([]byte("\x01k"), []byte("a value past nine bytes"))}}, msg)
		})
		tr.run(1_000_000)
		if err, ok := tr.answers[token]; !ok || err != nil {
			t.Fatalf("txn %d: answered %v, %v", token, ok, err)
		}
		return trioFormat
	}
	was := format()
	for _, m := range tr.ds {
		m.taking.Format = 1
	}
	tr.run(3_000_000)
	if f := format(); f != was {
		t.Fatalf("at level 1 the group writes format %d, before it %d", f, was)
	}
	for _, m := range tr.ds {
		m.taking.Format = 2
	}
	tr.run(3_000_000)
	if f := format(); f == was {
		t.Fatalf("at level 2 the group still writes format %d", f)
	}
}
