package ops

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// MountStatus is a mount: its node, volume and the pod from its publish path, its session, and
// whether it works, is cut off (its session fenced), waits for its volume record, refuses changes
// while a process relies on a lock its fence lost, failed to attach or stopped, with Why from its
// node, or is on a node this collector cannot reach; Locks is its node's "node-local until
// remount" for a mount whose locks exclude nothing beyond its node; SessionAgeUs, Previous and
// PreviousFencedAgeUs its session's history, and Oldest and OldestAgeUs its request in hand the
// longest, as Mount has them; Evicted who asked to evict the session it lost, its own once cut
// off or else its previous one, and why, "" when no node read asked.
type MountStatus struct {
	Node    uint32 `json:"node"`
	Volume  uint32 `json:"volume"`
	Name    string `json:"name" name:"yes"`
	Pod     string `json:"pod" name:"yes"`
	Path    string `json:"path" name:"yes"`
	Session uint64 `json:"session"`
	State   string `json:"state" name:"no"`
	Why     string `json:"why,omitempty" name:"no"`
	Locks   string `json:"locks,omitempty" name:"no"`

	SessionAgeUs        core.Tick `json:"session_age_us"`
	Previous            uint64    `json:"previous_session"`
	PreviousFencedAgeUs core.Tick `json:"previous_fenced_age_us"`
	Oldest              string    `json:"oldest_in_hand,omitempty" name:"no"`
	OldestAgeUs         core.Tick `json:"oldest_age_us,omitempty"`
	Evicted             string    `json:"evicted,omitempty" name:"no"`
}

func (v *view) mounts() []MountStatus {
	var out []MountStatus
	for _, f := range v.read {
		for _, m := range f.Mounts {
			s := MountStatus{Node: f.Node.ID, Volume: m.Volume, Path: m.Path, Session: f.Session.ID, State: "working", Locks: m.Locks,
				SessionAgeUs: m.SessionAgeUs, Previous: m.Previous, PreviousFencedAgeUs: m.PreviousFencedAgeUs,
				Oldest: m.Oldest, OldestAgeUs: m.OldestAgeUs}
			switch {
			case v.fenced(f.Session.ID):
				s.State = "cut off"
			case m.State == "waiting for volume record" || m.State == "attach failed" || m.State == "refusing changes" || m.State == "stopped":
				s.State, s.Why = m.State, m.Error
			}
			if s.State == "cut off" {
				s.Evicted = v.evicted(s.Session)
			} else if s.Previous != 0 {
				s.Evicted = v.evicted(s.Previous)
			}
			if k := v.in.Kube; k != nil {
				for _, p := range k.Pods {
					if p.UID != "" && strings.Contains(m.Path, "/pods/"+p.UID+"/") {
						s.Pod = p.Namespace + "/" + p.Name
					}
				}
				for _, pv := range k.Volumes {
					if pv.Handle == strconv.FormatUint(uint64(m.Volume), 10) {
						s.Name = pv.Claim
					}
				}
			}
			out = append(out, s)
		}
	}
	if v.ctl != nil {
		for _, e := range v.ctl.Sessions.Sessions {
			if v.facts(e.Node) == nil {
				m := MountStatus{Node: e.Node, Session: e.ID, State: "can't reach"}
				if e.Fenced != 0 {
					m.State, m.Evicted = "cut off", v.evicted(e.ID)
				}
				out = append(out, m)
			}
		}
	}
	return out
}

// evicted is the newest ask to evict session among the nodes read, as explain mount prints it.
func (v *view) evicted(session uint64) string {
	var newest *EvictAsk
	var by uint32
	for _, f := range v.read {
		for i, a := range f.Evicted {
			if a.Session == session && (newest == nil || a.AgeUs < newest.AgeUs) {
				newest, by = &f.Evicted[i], f.Node.ID
			}
		}
	}
	if newest == nil {
		return ""
	}
	s := fmt.Sprintf("session %d, asked by %s for group %d %s ago: %s", session, NodeName(by), newest.Group, us(newest.AgeUs), newest.Reason)
	if newest.Inode != 0 {
		s += fmt.Sprintf(" (inode %#x of volume %d)", newest.Inode, newest.Volume)
	}
	return s
}

func (v *view) fenced(session uint64) bool {
	if v.ctl == nil || session == 0 {
		return false
	}
	i := slices.IndexFunc(v.ctl.Sessions.Sessions, func(e SessionEntry) bool { return e.ID == session })
	return i >= 0 && v.ctl.Sessions.Sessions[i].Fenced != 0
}

func countMounts(ms []MountStatus, node uint32) int {
	return len(slices.DeleteFunc(slices.Clone(ms), func(m MountStatus) bool { return m.Node != node }))
}

func mountName(m MountStatus) string {
	switch {
	case m.Pod != "":
		return m.Pod + "'s mount of volume " + cmp.Or(m.Name, strconv.FormatUint(uint64(m.Volume), 10))
	case m.Volume != 0:
		return "the mount of volume " + cmp.Or(m.Name, strconv.FormatUint(uint64(m.Volume), 10))
	}
	return fmt.Sprintf("session %d", m.Session)
}

func mountArg(m MountStatus) string {
	if m.Pod != "" {
		return m.Pod
	}
	return strconv.FormatUint(uint64(m.Volume), 10)
}
