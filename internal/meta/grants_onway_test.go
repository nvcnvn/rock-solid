package meta

import (
	"fmt"
	"testing"
)

// uncounted is why the leader counts m, the only mount with a grant or a buffer, at less than it has of either.
func uncounted(m *grantMount) error {
	g, b, _ := m.gc.Granted(1)
	if n := m.r.ctl.countOf(&m.r.ctl.sess.Sessions[0], entryOf(m.r.ctl, m.id)); n < max(g, b) {
		return fmt.Errorf("the mount holds a grant of %v MiB with %v buffered, and the leader counts %v", inMiB([]uint64{g}), inMiB([]uint64{b}), inMiB([]uint64{n}))
	}
	return nil
}

// A mount sends a heartbeat each second whether or not the last was answered, and heartbeats and answers can be late or
// overtaken. The leader counts all the mount can hold by then, and nothing once it holds nothing. A case that names a rule
// fails with it taken away.
func TestAGrantOnItsWayIsCounted(t *testing.T) {
	for _, c := range []struct {
		name string
		rule grantPlants
		run  func(r *grantRun, m *grantMount)
	}{
		{"two heartbeats that ask for nothing overtake the answer", grantPlants{echoByValue: true}, func(r *grantRun, m *grantMount) {
			m.gc.Wrote(1, mib(100), r.now)
			late := m.ask(m.beat())
			r.tick(2 * sec)
			m.gc.Wrote(1, 0, r.now)
			m.ask(m.beat())
			m.ask(m.beat())
			m.take(late)
		}},
		{"an earlier leader's answer to a later heartbeat arrives first", grantPlants{anyAnswer: true}, func(r *grantRun, m *grantMount) {
			first := m.beat()
			m.gc.Wrote(1, mib(100), r.now)
			second := m.beat()
			r.tick(2 * sec)
			m.gc.Wrote(1, 0, r.now)
			earlier := m.ask(m.beat())
			pl := r.ctl.gplant
			r.leaderChange()
			r.ctl.gplant = pl
			m.take(m.ask(first))
			late := m.ask(second)
			m.take(earlier)
			m.ask(m.beat())
			m.take(late)
		}},
		{"a heartbeat from before the mount buffered arrives once the pool is full", grantPlants{lateBeat: true}, func(r *grantRun, m *grantMount) {
			late := m.beat()
			m.gc.Wrote(1, mib(100), r.now)
			m.renew()
			m.gc.Buffer(1, mib(50), r.now)
			r.live[0] = r.blocks
			r.fills()
			m.renew()
			m.renew()
			m.ask(late)
		}},
		{"a heartbeat arrives twice, the second time once the pool is full", grantPlants{}, func(r *grantRun, m *grantMount) {
			m.gc.Wrote(1, mib(100), r.now)
			b := m.beat()
			first := m.ask(b)
			r.live[0] = r.blocks
			r.fills()
			m.ask(b)
			m.take(first)
		}},
	} {
		for i, pl := range []grantPlants{{}, c.rule} {
			if i == 1 && pl == (grantPlants{}) {
				continue
			}
			r := roomy(t, 2)
			r.ctl.gplant = pl
			m := &grantMount{sessClient: *r.sess[0], r: r, inc: 1}
			m.gc.Wrote(1, 0, r.now)
			m.renew()
			c.run(r, m)
			if g, b, _ := m.gc.Granted(1); max(g, b) == 0 {
				t.Fatalf("%s: the mount holds nothing: the case shows nothing", c.name)
			}
			err := uncounted(m)
			if pl == (grantPlants{}) {
				if err != nil {
					t.Errorf("%s: %v", c.name, err)
				}
				_, b, _ := m.gc.Granted(1)
				m.gc.Flushed(1, b)
				r.tick(2 * sec)
				m.gc.Wrote(1, 0, r.now)
				m.renew()
				m.renew()
				if e := entryOf(r.ctl, m.id); e.count != 0 {
					t.Errorf("%s: the leader counts %v MiB for a mount that holds nothing", c.name, inMiB([]uint64{e.count}))
				}
			} else if err == nil {
				t.Errorf("%s: passes with its rule taken away", c.name)
			}
		}
	}
}

// A mount whose answers are all lost goes on with the grant it has. The leader remembers as many grants as the mount would
// still take an answer for, and counts the one it holds however long ago that was.
func TestAMountThatHearsNoAnswerIsCountedAndBounded(t *testing.T) {
	r := roomy(t, 2)
	m := &grantMount{sessClient: *r.sess[0], r: r, inc: 1}
	m.gc.Wrote(1, mib(64), r.now)
	m.renew()
	m.gc.Wrote(1, mib(128), r.now)
	never := m.ask(m.beat())
	r.tick(2 * sec)
	m.gc.Wrote(1, 0, r.now)
	for range 2 * MaxUnanswered {
		m.ask(m.beat())
		if err := uncounted(m); err != nil {
			t.Fatal(err)
		}
	}
	if e := entryOf(r.ctl, m.id); len(e.sent) != MaxUnanswered || e.count != mib(64) {
		t.Errorf("the leader remembers %d grants and counts %v MiB, want %d and the 64 held", len(e.sent), inMiB([]uint64{e.count}), MaxUnanswered)
	}
	m.take(never)
	if err := uncounted(m); err != nil {
		t.Error(err)
	}
}
