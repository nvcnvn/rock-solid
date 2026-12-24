package ops

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// DrainWait is a purge entry's wait on a mount that has the file open: the mount's session and node, the file, how
// long the drain has run, whether the leader's session table shows the session fenced, so only the fence's
// acknowledgment is waited for, and whether the mount last said a write of the file is still in flight, which keeps it
// from being evicted, and to which PG, or said nothing.
type DrainWait struct {
	Session  uint64    `json:"session"`
	Node     uint32    `json:"node"`
	Volume   uint32    `json:"volume"`
	Inode    uint64    `json:"inode"`
	ForUs    core.Tick `json:"for_us"`
	Fenced   bool      `json:"fenced"`
	Flushing bool      `json:"flushing"`
	PG       *PGName   `json:"pg,omitempty"`
}

// RefusedEviction is an ask to evict a live session that the leader refused, as the control plane itself kept the
// session from serving until lately: the node that last asked, how long ago, and whether the session's restarted
// daemon still waits for the storage nodes to hold the session table. The leader forgets it a minute after the last ask.
type RefusedEviction struct {
	Session uint64    `json:"session"`
	AskedBy uint32    `json:"asked_by"`
	AgeUs   core.Tick `json:"age_us"`
	Waits   bool      `json:"incarnation_waits"`
}

// refused says who asked to evict session and why the leader did not, with the storage nodes its daemon waits for,
// "" when the leader refused no ask lately.
func (v *view) refused(session uint64) string {
	if v.leader == nil {
		return ""
	}
	i := slices.IndexFunc(v.leader.Refused, func(r RefusedEviction) bool { return r.Session == session })
	if i < 0 {
		return ""
	}
	r := v.leader.Refused[i]
	text := fmt.Sprintf("%s asked to evict it %s ago and the control-plane leader refused, as ", NodeName(r.AskedBy), us(r.AgeUs).Round(time.Second))
	if r.Waits {
		return text + "its restarted daemon serves again only once every storage node with a disk up holds the newest session table" + v.fenceLacks()
	}
	return text + "it had only just let the session serve again; a node that still does not answer is evicted at a later ask"
}

// PurgeFacts is a led group's purger: whether one runs, whether its node holds the placement table it waits for
// before it starts and, while it holds none, how long it has been up without, the purge entries its last scan
// found in the slots it read up to the one that gave a run (not the whole list), and how long it has gone without finding none, recording progress or removing a run while some are;
// and its last whole pass over the slots with any key, which every entry waits for its turn in: the slots it read and how long it took, 0 before one ended;
// and the oldest drain an entry still waits for, and the entry left longest for a chunk that can't be freed yet, and the one found longest that can't be read, each nil for none.
type PurgeFacts struct {
	Running   bool         `json:"running"`
	HasTable  bool         `json:"has_table"`
	NoTableUs core.Tick    `json:"no_table_us"`
	Pending   uint32       `json:"pending"`
	StalledUs core.Tick    `json:"stalled_us"`
	PassSlots uint32       `json:"pass_slots"`
	PassUs    core.Tick    `json:"pass_us"`
	Drain     *DrainWait   `json:"drain,omitempty"`
	Left      *PurgeLeft   `json:"left,omitempty"`
	Unread    *PurgeUnread `json:"unread,omitempty"`
}

// PurgeUnread is a file whose purge entry does not decode, for how long the leader has found it so, and how many files
// have one. The purger keeps it, as it can't tell what the entry frees.
type PurgeUnread struct {
	Volume uint32    `json:"volume"`
	Inode  uint64    `json:"inode"`
	ForUs  core.Tick `json:"for_us"`
	Files  uint32    `json:"files"`
}

// PurgeLeft is a file whose purge waits for one of its chunks while the purger goes on with other files: the chunk and
// its PG, for how long, whether the chunk is unfound, as no disk that is up holds its newest copy, whether the PG
// refused to free it, as with no space, or, with neither, does not answer, and how many files wait so.
type PurgeLeft struct {
	Volume  uint32    `json:"volume"`
	Inode   uint64    `json:"inode"`
	Chunk   uint32    `json:"chunk"`
	PG      *PGName   `json:"pg,omitempty"`
	ForUs   core.Tick `json:"for_us"`
	Unfound bool      `json:"unfound"`
	Refused bool      `json:"refused"`
	Files   uint32    `json:"files"`
}

// drainWait says which mount the purger waits for, for how long, what ends the wait and what to do when nothing will.
func (v *view) drainWait(d *DrainWait) string {
	node, fenced := d.Node, d.Fenced || v.fenced(d.Session)
	if v.ctl != nil && node == 0 {
		if i := slices.IndexFunc(v.ctl.Sessions.Sessions, func(e SessionEntry) bool { return e.ID == d.Session }); i >= 0 {
			node = v.ctl.Sessions.Sessions[i].Node
		}
	}
	who := NodeName(node)
	if node == 0 {
		who = "a mount"
	}
	text := fmt.Sprintf("%s (session %d) to drain inode %#x of volume %d, for %s: ", who, d.Session, d.Inode, d.Volume, (time.Duration(d.ForUs) * time.Microsecond).Round(time.Second))
	switch {
	case fenced:
		return text + "its session is fenced, and the purge starts once every storage node with a disk up holds the fence" + v.fenceLacks()
	case d.Flushing:
		return text + "the node runs and its I/O of the file waits on " + v.drainPG(d.PG, node)
	case d.Node == 0:
		return text + "the session table the leader holds lists no node for it yet, and it is asked once a newer one does"
	}
	if r := v.refused(d.Session); r != "" {
		return text + "the node has not answered; " + r
	}
	return text + "the node has not answered, and is evicted once it says nothing for recall_timeout"
}

// sessionsWaitMin is how long a leader waits for a session table before status says so: a fetch takes a round trip.
const sessionsWaitMin = 3 * time.Second

// waitsSessions says that lead, a group's leader read or nil, holds its clients' requests until its node has a newer
// session table, and what to look at.
func (v *view) waitsSessions(lead *Replica) string {
	if lead == nil || us(lead.SessionsWaitUs) < sessionsWaitMin {
		return ""
	}
	text := fmt.Sprintf("its leader has held clients' requests for %s until its node has the session table's version %d", us(lead.SessionsWaitUs).Round(time.Second), lead.SessionsWant)
	if v.ctl != nil && v.ctl.Sessions.Version < lead.SessionsWant {
		return text + fmt.Sprintf(", which the control plane, at version %d, does not have", v.ctl.Sessions.Version)
	}
	return text + ": check that the node reaches the control-plane leader"
}

// fenceLacks names the storage nodes that keep the newest session table from being acknowledged: those with a disk
// up that hold an older one, and those not read.
func (v *view) fenceLacks() string {
	if v.ctl == nil {
		return ""
	}
	var lack, unread []string
	for _, e := range v.ctl.Disks {
		if n := NodeName(e.Node); e.Up && !slices.Contains(lack, n) && !slices.Contains(unread, n) {
			if f := v.facts(e.Node); f == nil {
				unread = append(unread, n)
			} else if f.Map.Sessions < v.ctl.Sessions.Version {
				lack = append(lack, n)
			}
		}
	}
	text := ""
	if len(lack) > 0 {
		text = "; not yet: " + strings.Join(lack, ", ") + " (check that it reaches the control-plane leader)"
	}
	if len(unread) > 0 {
		text += "; not read, so unknown: " + strings.Join(unread, ", ")
	}
	return text
}

// drainPG says of the PG that node's I/O waits on whether it can serve it, and sends the operator to node when it does.
func (v *view) drainPG(name *PGName, node uint32) string {
	const end = "; the purge ends once it is done"
	if name == nil {
		return "a PG" + end
	}
	pg := pgNames([]PGName{*name})
	pgs := v.pgs()
	i := pgAt(pgs, name)
	switch {
	case i >= 0 && pgs[i].Up < pgs[i].MinLive:
		return fmt.Sprintf("PG %s, which serves none while fewer than min_live of its members are up (%d of %d now)", pg, pgs[i].Up, pgs[i].MinLive) + end
	case i < 0 || !pgs[i].Known || pgs[i].Health == Unavailable:
		return "PG " + pg + ", which is not known to serve it (rock-solid explain pg " + pg + ")" + end
	}
	prim := primaryOf(&pgs[i])
	return fmt.Sprintf("PG %s, which is active, so the fault is on the way there: check that %s reaches the PG's primary%s (%s); if it does and the wait goes on, restart the mount's daemon on it, which loses what its programs have not synced",
		pg, NodeName(node), prim, explainNode(node))
}

func pgAt(pgs []PGStatus, name *PGName) int {
	return slices.IndexFunc(pgs, func(p PGStatus) bool { return name != nil && p.Pool == name.Pool && p.PG == name.PG })
}

// primaryOf is ", " and the node of p's primary, "" when no member is up.
func primaryOf(p *PGStatus) string {
	if j := slices.IndexFunc(p.Members, func(m PGMember) bool { return m.Mark == "up" }); j >= 0 {
		return ", " + NodeName(p.Members[j].Node)
	}
	return ""
}

// purgeLeft says which file's purge waits for a chunk, why, and what ends the wait, for a purger on node.
func (v *view) purgeLeft(l *PurgeLeft, node uint32) string {
	text := fmt.Sprintf("it can't free chunk %d of inode %#x of volume %d, for %s: ", l.Chunk, l.Inode, l.Volume, (time.Duration(l.ForUs)*time.Microsecond).Round(time.Second)) + v.leftWhy(l.PG, l.Unfound, l.Refused, node)
	if l.Files > 1 {
		text += fmt.Sprintf("; %d files wait so", l.Files)
	}
	return text + "; a write that extends such a file waits too, other files' purges go on"
}

// purgeUnread says which file's purge entry node, which runs the purger, can't read, what waits for it and what to do.
func purgeUnread(u *PurgeUnread, node uint32) string {
	text := fmt.Sprintf("it can't read the purge entry of inode %#x of volume %d, for %s, and keeps it: if %s runs an older version than other nodes, upgrade it; else take a support bundle and open an issue",
		u.Inode, u.Volume, (time.Duration(u.ForUs) * time.Microsecond).Round(time.Second), NodeName(node))
	if u.Files > 1 {
		text += fmt.Sprintf("; %d files have such an entry", u.Files)
	}
	return text + "; until it is read, a truncate of such a file fails with EIO, a write that extends it waits, and a delete frees no space; other files' purges go on"
}

// leftWhy says why node can't have a chunk of PG name freed, and what ends that.
func (v *view) leftWhy(name *PGName, unfound, refused bool, node uint32) (text string) {
	pg, pgs := "its PG", v.pgs()
	if name != nil {
		pg = "PG " + pgNames([]PGName{*name})
	}
	i := pgAt(pgs, name)
	switch {
	case unfound:
		text = "no disk that is up holds the chunk's newest copy; bring back a disk that held it, as a give-up takes every unfound chunk of " + pg + ", with the last writes of files still in use"
	case refused:
		text = pg + " refuses to free it, as a PG with a full disk does; make room on its disks"
	case i >= 0 && pgs[i].Known && pgs[i].Up >= pgs[i].MinLive && pgs[i].Health != Unavailable:
		text = pg + " is active but does not answer in time; it is tried again, and if this lasts, check that " + NodeName(node) + " reaches the PG's primary" + primaryOf(&pgs[i])
	default:
		text = pg + " does not serve; bring its disks back"
	}
	if name != nil {
		text += " (rock-solid explain pg " + pgNames([]PGName{*name}) + ")"
	}
	return text
}
