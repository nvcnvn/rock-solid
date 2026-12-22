package meta

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// TestTheExactWiresRefuseATrailingByte: the admin wire and the MetaStore's reclaim and drain asks
// keep refusing bytes past their fields (Across releases in docs/design/wire-messages.md).
func TestTheExactWiresRefuseATrailingByte(t *testing.T) {
	for name, c := range map[string]struct {
		enc func(pool core.BufPool, m *core.Msg) error
		dec func(pool core.BufPool, m *core.Msg) error
	}{
		"Admin": {func(pool core.BufPool, m *core.Msg) error {
			return EncodeAdmin(pool, 1, 4, &Admin{Op: AdminLost, Disk: 2}, m)
		},
			func(pool core.BufPool, m *core.Msg) error { _, err := DecodeAdmin(pool, m); return err }},
		"AdminAnswer": {func(pool core.BufPool, m *core.Msg) error {
			return EncodeAdminAnswer(pool, 1, 4, &AdminAnswer{Refused: "no", Failed: []FailedDevice{{Node: 2, Device: 9}}}, m)
		}, func(pool core.BufPool, m *core.Msg) error { _, err := DecodeAdminAnswer(pool, m); return err }},
		"Reclaim": {func(pool core.BufPool, m *core.Msg) error { return EncodeReclaim(pool, 5, 7, 1<<40, m) },
			func(pool core.BufPool, m *core.Msg) error { _, _, _, err := DecodeReclaim(pool, m); return err }},
		"Drain": {func(pool core.BufPool, m *core.Msg) error {
			return EncodeDrain(pool, 5, 7, &DrainAsk{Term: 9, ID: 4, Volume: 3, Inode: 11}, m)
		},
			func(pool core.BufPool, m *core.Msg) error { _, _, _, err := DecodeDrain(pool, m); return err }},
	} {
		pool := sim.NewPool(1<<20, 0)
		var m core.Msg
		if err := c.enc(pool, &m); err != nil {
			t.Fatal(err)
		}
		g, k, tok, _ := Peek(&m)
		body, err := msgBody(pool, k, &m)
		if err != nil || c.dec(pool, &m) != nil {
			t.Fatalf("%s: sample does not decode: %v", name, err)
		}
		var longer core.Msg
		if err := encodeBody(pool, g, k, tok, append(bytes.Clone(body), 0), &longer); err != nil {
			t.Fatal(err)
		}
		if c.dec(pool, &longer) == nil {
			t.Errorf("%s: decodes with a byte past its fields", name)
		}
	}
}
