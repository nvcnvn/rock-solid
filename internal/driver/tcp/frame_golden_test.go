package tcp

import (
	"encoding/hex"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// A frame's header and the hello are the first release's for good: an older release reads both before it learns
// anything of its peer (Across releases in docs/design/wire-messages.md).
func TestFramesKeepTheFirstReleasesBytes(t *testing.T) {
	hello := putHello(make([]byte, helloLen), core.NodeID{Node: 3, Loop: 2}, 1<<40+5)
	for _, c := range []struct {
		name string
		got  []byte
		want string
	}{
		{"hello", encode(kindHello, hello, nil), "01011000000000008a3d1f2403000000020000000500000000010000"},
		{"message", encode(kindMsg, []byte("abc"), []byte("data")), "010203000400000065e5016661626364617461"},
		{"message from a reserve", encode(kindReserve, []byte("abc"), []byte("data")), "010303000400000023b0063261626364617461"},
	} {
		if got := hex.EncodeToString(c.got); got != c.want {
			t.Errorf("%s: %s, the first release's is %s", c.name, got, c.want)
		}
	}
}
