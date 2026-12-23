package meta

import (
	"errors"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lease"
)

// An eviction, an owner's unanswered recall or an operator's, only stops renewals: the client's
// heartbeats are answered without renewing it, and it is fenced once the lease of its last renewal
// runs out, never at once; until then the leader lists it as evicted with the lease's time left,
// the node that first asked and when.
func TestAnEvictionOnlyStopsRenewals(t *testing.T) {
	r := newCtlRun(t)
	c := r.startSessions(1)[0]
	if err := r.ctl.Evict(c.id+1, 7, r.now); !errors.Is(err, ErrUnknownSession) {
		t.Fatalf("evicting an unknown session: %v", err)
	}
	for range SessionLease / sec {
		r.tick(sec)
		r.renew(c, r.now)
	}
	last := r.now
	if err := r.ctl.Evict(c.id, 7, r.now); err != nil {
		t.Fatal(err)
	}
	asked := r.now
	for r.now <= last+SessionLease+sec {
		r.tick(sec)
		r.sessStep()
		want := SessionHeld
		if r.now >= last+SessionLease {
			want = SessionFenced
		}
		if r.fenced(c.id) != (want == SessionFenced) {
			t.Fatalf("fenced %v %v after the last renewal", r.fenced(c.id), r.now-last)
		}
		if r.now == last+sec {
			if err := r.ctl.Evict(c.id, 8, r.now); err != nil {
				t.Fatal(err)
			}
		}
		listed, left, by, since := false, core.Tick(0), uint32(0), core.Tick(0)
		r.ctl.Evicting(lease.Time{Boot: r.now, Raw: r.raw}, func(id uint64, b uint32, s, l core.Tick) { listed, by, since, left = id == c.id, b, s, l })
		if listed != (want != SessionFenced) || listed && (left != last+SessionLease-r.now || by != 7 || since != asked) {
			t.Fatalf("evicting %v, asked by %d at %v, with %v left, %v after the last renewal", listed, by, since, left, r.now-last)
		}
		if st := r.renew(c, r.now); st != want {
			t.Fatalf("answer %d %v after the last renewal", st, r.now-last)
		}
	}
}

// A leader that loses its lease and regains it forgets every eviction, as a new leader does: it
// renews the session until an owner asks again.
func TestARegainedLeaseForgetsEvictions(t *testing.T) {
	r := newCtlRun(t)
	c := r.startSessions(1)[0]
	for range SessionLease / sec {
		r.tick(sec)
		r.renew(c, r.now)
	}
	if err := r.ctl.Evict(c.id, 7, r.now); err != nil {
		t.Fatal(err)
	}
	r.tick(sec)
	r.settle(&ControlInputs{Raw: r.raw})
	r.tick(sec)
	r.sessStep()
	if st := r.renew(c, r.now); st != SessionRenewed {
		t.Fatalf("answer %d once the lease was regained", st)
	}
}
