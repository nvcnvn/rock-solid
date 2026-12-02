package node

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A node fetches the session table at each heartbeat while the leader's last answer names a newer
// acknowledged version than it holds: the push that acknowledges fences goes once, and the node's
// report names only its version, so a lost push would keep a lock waiting on a fenced holder's key
// until the next version. A table with fences unacknowledged at the leader too is not fetched, so
// a churning table costs no fetch per heartbeat.
func TestALostAcknowledgingPushIsFetchedAgain(t *testing.T) {
	r := newRun(t, 1)
	answer := func(acked uint64) {
		r.from(ctl, func(pool core.BufPool, msg *core.Msg) error {
			return meta.EncodeDisks(pool, group, &meta.Membership{Acked: acked}, msg)
		})
	}
	beat := func(want int, why string) {
		t.Helper()
		r.event(core.Event{Kind: core.EvTimer, Timer: HeartbeatTimer})
		if n := len(r.sends(meta.KindSessionFetch)); n != want {
			t.Fatalf("%s: a heartbeat sent %d fetches, want %d", why, n, want)
		}
	}
	r.table(0, chunkstore.SessionTable{Version: 2, Acked: 1, Next: 3})
	answer(1)
	beat(0, "the leader acknowledged no more than the node holds")
	answer(2)
	beat(1, "the push acknowledging version 2 was lost")
	beat(1, "the fetch's answer was lost too")
	r.table(0, chunkstore.SessionTable{Version: 2, Acked: 2, Next: 3})
	beat(0, "the node holds the acknowledged version")
}
