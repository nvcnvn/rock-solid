package meta

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// A heartbeat that a daemon sent before it first wrote names no pool. It arrives late, after something that restarts a
// count of the leader's, and takes nothing from the grant the daemon holds and buffers under since.
func TestALateHeartbeatIsNotTheNewestWhateverTheLeaderStartedOver(t *testing.T) {
	leaseLost := func(r *grantRun) {
		r.ctl.Renew(r.at(), false, &SessionBeat{Session: r.sess[1].id, Request: 1}, &SessionAnswer{})
		r.fills()
	}
	for _, c := range []struct {
		name  string
		since func(r *grantRun)
	}{
		{"nothing", func(*grantRun) {}},
		{"the leader stood still", func(r *grantRun) {
			r.ctl.OnEvent(&core.Context{Now: r.now, Raw: r.raw}, &core.Event{Kind: core.EvResumed}, nil)
		}},
		{"the leader had no input for longer than a stall", func(r *grantRun) { r.tick(stallAfter + sec); r.fills() }},
		{"the leader lost its lease and has it back", leaseLost},
		{"another leader", (*grantRun).leaderChange},
		{"a session started and the table committed", func(r *grantRun) { r.ctl.StartSession(3, 99); r.fills() }},
		{"another session fenced", func(r *grantRun) {
			for !r.fenced(r.sess[1].id) {
				r.tick(sec)
				r.hearAll()
				var a SessionAnswer
				r.ctl.Renew(r.at(), true, &SessionBeat{Session: r.sess[0].id, Request: 1}, &a)
				r.fills()
			}
		}},
	} {
		for _, adopted := range []bool{false, true} {
			r := availableOf(t, mib(1024), 2)
			m := &grantMount{sessClient: *r.sess[0], r: r, inc: 1}
			m.req = 1000
			m.renew()
			if adopted {
				// A successor may number its heartbeats below its predecessor's.
				m.restart()
				m.req = 0
				m.renew()
			}
			late := m.beat()
			for range 3 {
				m.gc.Wrote(1, mib(8), r.now)
				m.renew()
			}
			if !m.gc.Buffer(1, mib(8), r.now) {
				t.Fatal("the daemon may not buffer")
			}
			c.since(r)
			m.ask(late)
			e := entryOf(r.ctl, m.id)
			counted := r.ctl.countOf(&r.ctl.sess.Sessions[0], e)
			if counted < mib(8) {
				t.Errorf("%s, adopted %v: the leader counts %d blocks of a mount that has %d buffered", c.name, adopted, counted, mib(8))
			}
		}
	}
}

// entryOf is session's entry in pool 1, nil if it has none.
func entryOf(c *Control, session uint64) *grantEntry {
	for i := range c.grants {
		if e := &c.grants[i]; e.session == session && e.pool == 1 {
			return e
		}
	}
	return nil
}

// The case above to its end: the mount's next heartbeat is lost, another mount asks for all it may have, and programs fill the
// disk to write_limit less what the leader counts. Every flush under a grant still finds room.
func TestNoGrantedFlushFindsTheDiskFullAfterTheLeaderStoodStill(t *testing.T) {
	size, live := mib(4096), mib(3500)
	r := newGrantRun(t, size, 0, 90, 2, live)
	m := &grantMount{sessClient: *r.sess[0], r: r, inc: 1}
	o := &grantMount{sessClient: *r.sess[1], r: r, inc: 1}
	m.renew()
	o.renew()
	late := m.beat()
	for range 4 {
		m.gc.Wrote(1, mib(256), r.now)
		m.renew()
		r.tick(sec)
		r.fills()
	}
	m.gc.Wrote(1, mib(256), r.now)
	m.renew()
	r.ctl.OnEvent(&core.Context{Now: r.now, Raw: r.raw}, &core.Event{Kind: core.EvResumed}, nil)
	m.ask(late)
	for range 2 {
		r.tick(sec * 3 / 4)
		r.fills()
		for range 3 {
			o.gc.Wrote(1, mib(256), r.now)
			o.renew()
		}
	}
	room := size*90/100 - live
	landed := room - min(r.Granted(), room)
	for _, x := range []*grantMount{m, o} {
		for x.gc.Buffer(1, mib(1), r.now) {
			x.gc.Flushed(1, mib(1))
			landed += mib(1)
		}
	}
	if landed > size-live {
		t.Errorf("the mounts' writes are %v MiB, and the disk has %v MiB free", inMiB([]uint64{landed}), inMiB([]uint64{size - live}))
	}
}
