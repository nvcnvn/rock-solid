package meta

import (
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/raftshard"
)

// A control-plane leader whose node the record holds in maintenance hands the group's leadership
// to a voter on another node (CtlHost.after's SetMaintenance), and the group stays led off it.
func TestAControlPlaneLeaderInMaintenanceHandsItsLeadershipOn(t *testing.T) {
	r := newHostGroupWith(t, 3, ctlLogConfig(), func(r *hostRun) { r.leasing = true })
	l := r.leading()
	if l < 0 {
		t.Fatal("no leader")
	}
	for i := 0; r.hs[l].Control() == nil; i++ {
		if i == 1000 {
			t.Fatalf("the leader runs no Control: leader %d, err %v, now %d", r.hs[l].Shard().Raft().Leader(), r.hs[l].Err(), r.now)
		}
		r.run(raftshard.TickInterval)
	}
	ctl := r.hs[l].Control()
	ctl.disks = append(ctl.disks, DiskEntry{RecordedDisk: chunkstore.RecordedDisk{ID: 1 << 30, Node: voterNode(uint64(l) + 1).Node}, Maint: true})
	for range 200 {
		r.run(raftshard.TickInterval)
	}
	if got := r.hs[l].Shard().Raft().Leader(); got == uint64(l)+1 || got == 0 {
		t.Fatalf("voter %d, its node in maintenance, sees leader %d", l+1, got)
	}
}

// handingOn is a group of three voters whose leader l has begun to hand its leadership to voter to, which
// is down with an entry missing, so that Raft drops what l proposes; l holds the operator's command, as request 1.
func handingOn(t *testing.T) (r *hostRun, l, to int, cmd Admin) {
	r = newHostGroupWith(t, 3, ctlLogConfig(), func(r *hostRun) { r.leasing = true })
	l = r.controlled()
	r.run(5_000_000)
	to = (l + 1) % 3
	r.down[to] = true
	if a := r.txnAt(l, 9, "x"); a == nil || a.Err != nil {
		t.Fatalf("the Txn answered %+v", a)
	}
	ctl := r.hs[l].Control()
	ctl.disks = append(ctl.disks, DiskEntry{RecordedDisk: chunkstore.RecordedDisk{ID: 1 << 30, Node: voterNode(uint64(l) + 1).Node}, Maint: true})
	for i := 0; i < 20 && r.hs[l].Shard().Raft().Status().LeadTransferee == 0; i++ {
		r.run(raftshard.TickInterval)
	}
	if got := r.hs[l].Shard().Raft().Status().LeadTransferee; got != uint64(to)+1 {
		t.Fatalf("the leader hands on to voter %d, want the one behind, %d", got, to+1)
	}
	cmd = Admin{Op: AdminExported, Export: ExportRecord{At: 5, Every: 60, Verified: true}}
	var m core.Msg
	if err := EncodeAdmin(r.pool, hostGroup, 1, &cmd, &m); err != nil {
		t.Fatal(err)
	}
	r.recvAt(l, operator, m)
	r.run(StepInterval)
	if got := r.answers(); len(got) != 0 {
		t.Fatalf("answered %+v while Raft takes no proposal", got)
	}
	return r, l, to, cmd
}

// Raft drops a leader's proposals while it hands its leadership on, which lasts until the voter it
// chose holds its whole log. A leader with something to commit meanwhile ends each event, and what
// it had to commit commits: by itself once the hand-off times out, and by the next leader once it
// succeeds, the operator's command line sending an unanswered command to it.
func TestALeaderHandingItsLeadershipOnEndsEachEvent(t *testing.T) {
	t.Run("TimesOut", func(t *testing.T) {
		r, l, _, _ := handingOn(t)
		var got []AdminAnswer
		for i := 0; i < 100 && len(got) == 0; i++ {
			r.run(StepInterval)
			got = r.answers()[1]
		}
		if len(got) != 1 || got[0].Refused != "" || r.hs[l].Control() == nil || r.hs[l].Control().Export().At != 5 {
			t.Fatalf("the leader answered %+v", got)
		}
	})
	t.Run("Succeeds", func(t *testing.T) {
		r, l, to, cmd := handingOn(t)
		r.down[to] = false
		for i := 0; i < 100 && r.hs[to].Control() == nil; i++ {
			r.run(StepInterval)
		}
		if r.hs[to].Control() == nil || r.hs[l].Control() != nil {
			t.Fatal("the hand-off did not succeed")
		}
		if an, ok := r.command(to, 1, cmd); !ok || an.Refused != "" || r.hs[to].Control().Export().At != 5 {
			t.Fatalf("the next leader answered %v, %+v", ok, an)
		}
	})
}

// The voters' nodes hold no disk, so no disk record can carry their marks: the leader's node marked,
// the leader writes the command's audit entry, answers, and then hands its leadership on.
func TestAControlPlaneVoterWithNoDiskHandsItsLeadershipOn(t *testing.T) {
	r := newHostGroupWith(t, 3, ctlLogConfig(), func(r *hostRun) { r.leasing = true })
	l := r.controlled()
	r.run(5_000_000)
	mark := Admin{Op: AdminMaintenance, Node: voterNode(uint64(l) + 1).Node, For: 600_000_000, Audit: AuditInfo{At: 7, Command: "upgrade", Args: "maintenance"}}
	if an, ok := r.command(l, 1, mark); !ok || an.Refused != "" {
		t.Fatalf("answered %v, %+v", ok, an)
	}
	r.run(5_000_000)
	n := r.controlled()
	if n == l {
		t.Fatalf("voter %d leads under its node's mark", l+1)
	}
	c := r.hs[n].Control()
	if es, err := c.AuditTail(r.hs[n].Shard().State(), 10, nil); err != nil || len(es) != 1 || es[0].Command != "upgrade" {
		t.Fatalf("the audit log holds %+v, %v", es, err)
	}
}

// The answer waits for the mark's audit entry, which with the other voters down never commits.
func TestAMarkOnAVoterWithNoDiskIsAnsweredOnceItsAuditEntryCommits(t *testing.T) {
	r := newHostGroupWith(t, 3, ctlLogConfig(), func(r *hostRun) { r.leasing = true })
	l := r.controlled()
	r.run(30_000_000)
	r.answers()
	r.down[(l+1)%3], r.down[(l+2)%3] = true, true
	var m core.Msg
	if err := EncodeAdmin(r.pool, hostGroup, 1, &Admin{Op: AdminMaintenance, Node: voterNode(uint64(l) + 1).Node, For: 600_000_000}, &m); err != nil {
		t.Fatal(err)
	}
	r.recvAt(l, operator, m)
	r.run(StepInterval)
	if got := r.answers(); len(got) != 0 {
		t.Fatalf("answered %+v with nothing committed", got)
	}
}

// Nothing else to commit, the leader commits the mark's audit entry by itself, and answers in the
// round trip that takes, not at its next change.
func TestAMarkOnAVoterWithNoDiskWaitsForNoOtherChange(t *testing.T) {
	r := newHostGroupWith(t, 3, ctlLogConfig(), func(r *hostRun) { r.leasing = true })
	l := r.controlled()
	r.run(30_000_000)
	r.answers()
	var m core.Msg
	if err := EncodeAdmin(r.pool, hostGroup, 1, &Admin{Op: AdminMaintenance, Node: voterNode(uint64((l+1)%3) + 1).Node, For: 600_000_000}, &m); err != nil {
		t.Fatal(err)
	}
	r.recvAt(l, operator, m)
	r.run(2 * StepInterval)
	if got := r.answers()[1]; len(got) != 1 || got[0].Refused != "" {
		t.Fatalf("answered %+v", got)
	}
}

// A voter's node that holds a disk is marked in the disk record, which a later leader reads.
func TestAMarkOnAVoterWithADiskIsItsDisks(t *testing.T) {
	r := newHostGroupWith(t, 3, ctlLogConfig(), func(r *hostRun) { r.leasing = true })
	l := r.controlled()
	r.run(5_000_000)
	node := voterNode(uint64((l+1)%3) + 1).Node
	r.opens(l, node)
	if an, ok := r.command(l, 1, Admin{Op: AdminMaintenance, Node: node, For: 600_000_000}); !ok || an.Refused != "" {
		t.Fatalf("answered %v, %+v", ok, an)
	}
	c := r.hs[l].Control()
	if len(c.voterMarks) != 0 || !slices.ContainsFunc(c.disks, func(d DiskEntry) bool { return d.Node == node && d.Maint }) {
		t.Fatalf("voter marks %+v, disks %+v", c.voterMarks, c.disks)
	}
}

// marked is a group of three voters with no disk, its leader, and the other two's nodes, the first
// under a maintenance mark for d.
func marked(t *testing.T, d core.Tick) (r *hostRun, l int, a, b uint32) {
	r = newHostGroupWith(t, 3, ctlLogConfig(), func(r *hostRun) { r.leasing = true })
	l = r.controlled()
	r.run(5_000_000)
	a, b = voterNode(uint64((l+1)%3)+1).Node, voterNode(uint64((l+2)%3)+1).Node
	if an, ok := r.command(l, 1, Admin{Op: AdminMaintenance, Node: a, For: d}); !ok || an.Refused != "" {
		t.Fatalf("answered %v, %+v", ok, an)
	}
	return r, l, a, b
}

// A voter's mark counts it out of the group's majority, so a second voter is refused one, in a dry
// run too, which leaves no mark; the mark ends by the operator's word, at its time, and once the
// voter, silent for node_down_after, is heard again.
func TestAMarkOnAVoterWithNoDiskEnds(t *testing.T) {
	const long = core.Tick(600_000_000)
	refuses := func(r *hostRun, l int, request uint64, b uint32) bool {
		an, ok := r.command(l, request, Admin{Op: AdminMaintenance, Node: b, For: long, DryRun: true})
		if !ok || an.Refused != "" && !strings.Contains(an.Refused, ErrGroupMajority.Error()) {
			t.Fatalf("answered %v, %+v", ok, an)
		}
		return an.Refused != ""
	}
	t.Run("Ended", func(t *testing.T) {
		r, l, a, b := marked(t, long)
		if an, _ := r.command(l, 2, Admin{Op: AdminMaintenance, Node: b, For: long, DryRun: true}); !strings.HasSuffix(an.Refused, "keeps 1 of 3 voters up, with node "+strconv.Itoa(int(a))+" in maintenance") {
			t.Fatalf("a second voter's mark beside node %d's answered %+v", a, an)
		}
		if an, ok := r.command(l, 3, Admin{Op: AdminMaintenance, Node: a, End: true}); !ok || an.Refused != "" {
			t.Fatalf("the end answered %v, %+v", ok, an)
		}
		if refuses(r, l, 4, b) || refuses(r, l, 5, a) {
			t.Fatal("the mark outlived its end, or a dry run left one")
		}
	})
	t.Run("Expired", func(t *testing.T) {
		r, l, _, b := marked(t, 20_000_000)
		r.run(15_000_000)
		if !refuses(r, l, 2, b) {
			t.Fatal("the mark ended before its time with its voter up")
		}
		r.run(10_000_000)
		if refuses(r, l, 3, b) {
			t.Fatal("the mark outlived its time")
		}
	})
	t.Run("Returned", func(t *testing.T) {
		r, l, a, b := marked(t, long)
		at := int(a - voterNode(1).Node)
		r.down[at] = true
		r.run(chunkstore.NodeDownAfter + 5_000_000)
		if an, ok := r.command(l, 2, Admin{Op: AdminMaintenance, Node: a, For: long}); !ok || an.Refused != "node "+strconv.Itoa(int(a))+": "+ErrNodeNotUp.Error() {
			t.Fatalf("a mark on a silent voter answered %v, %+v", ok, an)
		}
		if !refuses(r, l, 3, b) {
			t.Fatal("the mark ended while its voter was away")
		}
		r.down[at] = false
		r.run(10_000_000)
		if refuses(r, l, 4, b) {
			t.Fatal("the mark outlived its voter's return")
		}
	})
	t.Run("NoneNamed", func(t *testing.T) {
		r, l, a, b := marked(t, long)
		if an, ok := r.command(l, 2, Admin{Op: AdminMaintenance, Node: a, End: true}); !ok || an.Refused != "" {
			t.Fatalf("the end answered %v, %+v", ok, an)
		}
		r.down[a-voterNode(1).Node] = true
		r.run(chunkstore.NodeDownAfter + 5_000_000)
		if an, _ := r.command(l, 3, Admin{Op: AdminMaintenance, Node: b, For: long, DryRun: true}); !strings.HasSuffix(an.Refused, "keeps 1 of 3 voters up") {
			t.Fatalf("a mark beside a silent voter with none answered %+v", an)
		}
	})
}

// A second mark on a voter replaces its first: the voter's mark ends at the second's time, sooner here.
func TestASecondMarkOnAVoterReplacesTheFirst(t *testing.T) {
	r, l, a, b := marked(t, 600_000_000)
	if an, ok := r.command(l, 2, Admin{Op: AdminMaintenance, Node: a, For: 10_000_000}); !ok || an.Refused != "" {
		t.Fatalf("answered %v, %+v", ok, an)
	}
	r.run(15_000_000)
	if an, ok := r.command(l, 3, Admin{Op: AdminMaintenance, Node: b, For: 10_000_000, DryRun: true}); !ok || an.Refused != "" {
		t.Fatalf("answered %v, %+v", ok, an)
	}
}

// A voter whose mark committed stays maintained while another voter's mark waits for its audit entry.
func TestAVotersMarkWaitsForItsOwnAuditEntry(t *testing.T) {
	r := newHostGroupWith(t, 5, ctlLogConfig(), func(r *hostRun) { r.leasing = true })
	l := r.controlled()
	r.run(5_000_000)
	a, b := voterNode(uint64((l+1)%5)+1).Node, voterNode(uint64((l+2)%5)+1).Node
	if an, ok := r.command(l, 1, Admin{Op: AdminMaintenance, Node: a, For: 600_000_000}); !ok || an.Refused != "" {
		t.Fatalf("answered %v, %+v", ok, an)
	}
	for i := range r.down {
		r.down[i] = i != l
	}
	var m core.Msg
	if err := EncodeAdmin(r.pool, hostGroup, 2, &Admin{Op: AdminMaintenance, Node: b, For: 600_000_000}, &m); err != nil {
		t.Fatal(err)
	}
	r.recvAt(l, operator, m)
	c := r.hs[l].Control()
	if got := c.VotersMaintained(nil); len(c.voterMarks) != 2 || !slices.Equal(got, []uint32{a}) {
		t.Fatalf("maintained %v of the marks %+v, want node %d alone", got, c.voterMarks, a)
	}
}

// A leader that holds no shard map yet names no group, so no voter.
func TestNoVoterIsDisklessBeforeTheShardMap(t *testing.T) {
	if new(Control).diskless(1) {
		t.Fatal("node 1 holds a voter of no group")
	}
}

// The leader's node in maintenance by the operator's command, one other voter renews its leases while
// its disk makes nothing durable, so a hand-off to it times out. The operator's next command, sent to
// whoever leads until it is answered, commits.
func TestAMarkedLeaderBesideAVoterWhoseDiskHangsStarvesNoCommand(t *testing.T) {
	for off := 1; off <= 2; off++ {
		r := newHostGroupWith(t, 3, ctlLogConfig(), func(r *hostRun) { r.leasing = true })
		l := r.controlled()
		r.run(5_000_000)
		node, hung := voterNode(uint64(l)+1).Node, (l+off)%3
		r.opens(l, node)
		if !r.txnHolding(l, hung, 9) {
			t.Fatal("the leader answered no Txn")
		}
		send := func(i int, request uint64, a Admin) {
			var m core.Msg
			if err := EncodeAdmin(r.pool, hostGroup, request, &a, &m); err != nil {
				t.Fatal(err)
			}
			r.do(i, func(ctx *core.Context, out *CtlHostOutput) {
				r.hs[i].OnEvent(ctx, &core.Event{Kind: core.EvNetRecv, Peer: operator, Msg: m}, out)
			})
			r.drainHolding(hung)
		}
		send(l, 1, Admin{Op: AdminMaintenance, Node: node, For: 600_000_000})
		done, handed := false, false
		for from, asked := r.now, r.now; r.now-from < 10_000_000 && !(done && handed); {
			r.runHolding(raftshard.TickInterval, hung)
			for i, h := range r.hs {
				c := h.Control()
				if c == nil || i == hung {
					continue
				}
				done, handed = done || c.Export().At == 5, handed || i != l
				if r.now-asked > 200_000 {
					asked = r.now
					send(i, 2, Admin{Op: AdminExported, Export: ExportRecord{At: 5, Every: 60, Verified: true}})
				}
			}
		}
		if !done || !handed {
			t.Errorf("voter %d's disk hung: in 10 s the command committed: %v, the leadership moved: %v", hung+1, done, handed)
		}
	}
}
