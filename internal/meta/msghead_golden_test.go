package meta

import (
	"encoding/hex"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// The head every message of this package starts with, protocol byte, group, kind and token, and the body's length
// after it when the body travels in a pool buffer, are the first release's: exactWire and nodeWire freeze bodies alone.
func TestTheMessageHeadKeepsTheFirstReleasesBytes(t *testing.T) {
	for _, c := range []struct {
		body int
		want string
	}{{1, "02010000000000000040040000000000000000"}, {300, "0201000000000000004004000000000000002c010000"}} {
		pool := sim.NewPool(1<<20, 0)
		var m core.Msg
		if err := encodeBody(pool, 1, KindTxn, 4, make([]byte, c.body), &m); err != nil {
			t.Fatal(err)
		}
		if got := hex.EncodeToString(m.Inline()); got != c.want {
			t.Errorf("a body of %d bytes: head %s, the first release's is %s", c.body, got, c.want)
		}
	}
}
