package chunkstore

import (
	"bytes"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// A primary whose own disk lacks nothing only passes a recovery write on to its members, and logs none of it. With no answer
// from its member, the write ends at the next decision the disk persists, which here lists the chunk on that disk:
//  1. A write reaches disks 1 and 3 alone. Interval 2 keeps nothing of it, and disk 1, the primary, has disk 3 drop it, unheard.
//  2. Disk 1 is down for the next write, which the others take.
//  3. Disk 1 is back, as the primary or a member, and lists that write. The old recovery write ends, and changes nothing there:
//     the disk lists the chunk until its own refill, and then serves the second write.
func TestConformScriptedLateRelay(t *testing.T) {
	t.Parallel()
	one, two, three := Member{Disk: 1}, Member{Disk: 2}, Member{Disk: 3}
	for name, back := range map[string][]Member{"primary": {one, two, three}, "member": {two, three, one}} {
		c := newRCluster(t, rtable(1, 2))
		c.conformBegin()
		ch := chunkIn(pg0, 1, 0)
		until := func(what string, ok func() bool) {
			t.Helper()
			for i := 0; !ok(); i++ {
				if i > 1_000_000 || !c.step() {
					t.Fatalf("%s: disk 1 never %s", name, what)
				}
			}
		}
		relays := func() bool {
			st := c.reps[0].Store()
			ci, ok := st.chunkOf[PoolChunk{testPool, ch}]
			return ok && slices.ContainsFunc(st.chunks[ci].pending, func(oi int32) bool { return st.ops[oi].req.Recover && st.ops[oi].req.Relay })
		}
		c.s.Partition(0, 1, false)
		c.write(pg0, ch, 0, bytes.Repeat([]byte{7}, core.BlockSize))
		until("reached disk 3", func() bool { return c.newest(0, ch) != 0 && c.newest(2, ch) != 0 })
		c.s.Heal(0, 1)
		c.publish(c.next(members(one, three, two)), false)
		until("led again", func() bool {
			l := c.reps[0].lead(pg0)
			return l >= 0 && c.reps[0].leads[l].interval == 2 && c.reps[0].leads[l].active
		})
		c.s.Partition(0, 2, true)
		until("passed the write on", relays)
		gone := one
		gone.Mark = MarkDown
		c.publish(c.next(members(two, three, gone)), true)
		id := c.write(pg0, ch, 0, bytes.Repeat([]byte{9}, core.BlockSize))
		c.until(id)
		if rp := c.reply(id); rp.Status != StatusOK || !relays() {
			t.Fatalf("%s: the second write answered %+v, the recovery write waits: %v", name, rp, relays())
		}
		c.s.Heal(0, 2)
		c.publish(c.next(members(back...)), false)
		until("ended the recovery write", func() bool { return !relays() })
		if l := c.listed(0, ch); l.Listed != c.newest(1, ch) || l.ListedIn != 4 || l.Whole != 0 {
			t.Errorf("%s: as the recovery write ends disk 1 has %+v, want %#x listed in interval 4", name, l, c.newest(1, ch))
		}
		c.runFor(10_000_000)
		if status, data := readBlock(c, ch); status != StatusOK || data[0] != 9 || c.listed(0, ch).ListedIn != 0 {
			t.Errorf("%s: a read answers %v, bytes %v, disk 1 has %+v, want the second write everywhere", name, status, data[:min(1, len(data))], c.listed(0, ch))
		}
		conformWrite(t, "scripted-late-relay-"+name, c)
	}
}
