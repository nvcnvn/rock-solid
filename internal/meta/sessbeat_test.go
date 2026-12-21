package meta

import (
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lease"
	collector "github.com/nvcnvn/rock-solid/internal/ops"
)

func TestClientLeaseHeartbeatIsTheDiffs(t *testing.T) {
	if got := time.Duration(ClientLease.Heartbeat) * time.Microsecond; got != collector.SessionHeartbeat {
		t.Fatalf("a session renews every %v; rock-solid facts --diff counts %v", got, collector.SessionHeartbeat)
	}
}

// A late answer to a heartbeat of an earlier start of the daemon, renewal or fence, answers no
// heartbeat of the next: each start numbers its heartbeats from the base its node's start draws.
func TestAnEarlierStartsSessionAnswerAnswersNoBeatOfTheNext(t *testing.T) {
	r := newCtlRun(t)
	g, at := core.NodeID{Node: 100}, lease.Time{Boot: sec, Raw: sec}
	var beats [2]SessionBeat
	var scs [2]*SessionClient
	for i := range scs {
		sc := NewSessionClient(ClientLease, 3, uint64(i+1)<<32, core.NewRand(uint64(i+1)))
		req, _ := sc.Starting()
		r.ctl.StartSession(3, req)
		for _, s := range r.sessStep().Started {
			sc.Started(s.Request, s.ID)
		}
		if !sc.Beat(g, at, &beats[i]) {
			t.Fatalf("start %d sent no heartbeat", i+1)
		}
		scs[i] = sc
	}
	r.sessStep()
	var a SessionAnswer
	if !r.ctl.Renew(r.at(), true, &beats[0], &a) || a.Status != SessionRenewed {
		t.Fatalf("start 1's heartbeat answered %+v", a)
	}
	next, later := scs[1], lease.Time{Boot: 2 * sec, Raw: 2 * sec}
	next.Answer(g, 1, &a, later)
	if _, _, age := next.Held(lease.Time{Boot: 3 * sec, Raw: 3 * sec}); age != 0 {
		t.Fatalf("start 1's renewal of request %#x answered start 2's heartbeat %#x", a.Request, beats[1].Request)
	}
	a.Status = SessionFenced
	if next.Answer(g, 1, &a, later); next.Session() == 0 {
		t.Fatalf("start 1's fence of request %#x started start 2's session %d over", a.Request, beats[1].Session)
	}
}
