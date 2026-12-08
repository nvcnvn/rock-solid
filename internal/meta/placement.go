// Package meta is the MetaStore: a shard's state machine and the replica that proposes and applies its Txns, and where the control-plane leader places each Raft group's voters.
package meta

import (
	"bytes"
	"encoding/binary"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
)

// Voters is how many voters each group has.
const Voters = 3

// Replica is one voter of a group in the shard map: its Raft replica ID and the node and disk that hold it.
type Replica struct {
	ID   uint64
	Node uint32
	Disk uint32
}

// Group is a Raft group's entry in the shard map: the first key of its range, which runs to the
// next group's Start, its voters, the last replica ID it handed out, which no later replica reuses,
// and Boot, its first plan's voters, IDs 1 to Boot, which boot with one another as the group's
// configuration; a replica any later plan adds joins with empty storage.
type Group struct {
	ID     uint64
	Start  []byte
	Voters []Replica
	LastID uint64
	Boot   uint64
}

// ShardMap is every Raft group's key range, by which a Txn routes, and the control-plane
// leader's plan for its voters, which the group's leader drives its configuration toward.
type ShardMap struct {
	Groups []Group
}

// Halt is a voter to replace on another node once stuck for refill_after: halted at a committed entry it could not decode or a verdict that halted it, as its node reports with the entry's index, or not holding its plan, as the leader counts; its group, its replica ID, and since when.
type Halt struct {
	Group, ID, Index uint64
	Cause            HaltCause
	Since            core.Tick
}

// PlaceVoters returns the shard map after m: a voter whose disk's log is gone, whose disk has
// been down for refill_after, or whose disk now reports from another node, replaced, and one stuck
// in halts for refill_after replaced on another node, and each group filled to Voters, one
// voter per node in nodes, each new one under a new replica ID on the up disk with the fewest
// voters of any group; a group's first fill sets its Boot. A voter with nowhere to go stays.
func PlaceVoters(m *ShardMap, nodes []uint32, disks []chunkstore.RecordedDisk, halts []Halt, now core.Tick) ShardMap {
	load := make([]int, len(disks))
	next := ShardMap{Groups: make([]Group, len(m.Groups))}
	for i, g := range m.Groups {
		g.Voters = slices.Clone(g.Voters)
		next.Groups[i] = g
		for _, v := range g.Voters {
			if k := find(disks, v.Disk); k >= 0 {
				load[k]++
			}
		}
	}
	for gi := range next.Groups {
		g := &next.Groups[gi]
		for i, v := range g.Voters {
			k := find(disks, v.Disk)
			if k < 0 {
				continue
			}
			h := halted(halts, g.ID, v.ID, now)
			if !h && !replaced(&v, &disks[k], now) {
				continue
			}
			if c := best(g, i, h, nodes, disks, load); c >= 0 {
				load[k]--
				g.Voters[i] = g.add(&disks[c], load, c)
			}
		}
		first := g.LastID == 0
		for len(g.Voters) < Voters {
			c := best(g, -1, false, nodes, disks, load)
			if c < 0 {
				break
			}
			g.Voters = append(g.Voters, g.add(&disks[c], load, c))
		}
		if first {
			g.Boot = g.LastID
		}
	}
	return next
}

// replaced reports whether voter v on disk d is replaced at now: d's log is gone, d has been down
// for refill_after, or d now reports from another node than v was placed on, which would put two
// voters of a group on one node.
func replaced(v *Replica, d *chunkstore.RecordedDisk, now core.Tick) bool {
	return d.Gone || d.Node != v.Node || !d.Up && now-min(d.DownSince, now) >= chunkstore.RefillAfter
}

// halted reports whether voter id of group has been stuck in halts for refill_after at now.
func halted(halts []Halt, group, id uint64, now core.Tick) bool {
	for _, h := range halts {
		if h.Group == group && h.ID == id && now-min(h.Since, now) >= chunkstore.RefillAfter {
			return true
		}
	}
	return false
}

// best is the index in disks of the up disk with the fewest voters, the lower ID on a tie, on a
// node in nodes that holds no voter of g but the one at skip, and not that voter's disk, nor,
// offNode, its node, or -1.
func best(g *Group, skip int, offNode bool, nodes []uint32, disks []chunkstore.RecordedDisk, load []int) int {
	c := -1
	for k := range disks {
		d := &disks[k]
		if !d.Up || !slices.Contains(nodes, d.Node) || holds(g, skip, d.Node, disks) || skip >= 0 && (d.ID == g.Voters[skip].Disk || offNode && d.Node == g.Voters[skip].Node) {
			continue
		}
		if c < 0 || load[k] < load[c] || load[k] == load[c] && d.ID < disks[c].ID {
			c = k
		}
	}
	return c
}

// holds reports whether a voter of g other than the one at skip is on a disk that reports from node.
func holds(g *Group, skip int, node uint32, disks []chunkstore.RecordedDisk) bool {
	for i, v := range g.Voters {
		on := v.Node
		if k := find(disks, v.Disk); k >= 0 {
			on = disks[k].Node
		}
		if i != skip && on == node {
			return true
		}
	}
	return false
}

// add hands out g's next replica ID on disk d, the k-th, counting it in load.
func (g *Group) add(d *chunkstore.RecordedDisk, load []int, k int) Replica {
	g.LastID++
	load[k]++
	return Replica{ID: g.LastID, Node: d.Node, Disk: d.ID}
}

func find(disks []chunkstore.RecordedDisk, id uint32) int {
	return slices.IndexFunc(disks, func(d chunkstore.RecordedDisk) bool { return d.ID == id })
}

// A group's shard map entry: its range start as length and bytes, its last replica ID, its boot
// voters, its voter count, then each voter's replica ID, node and disk, all as uvarints.
func appendGroup(dst []byte, g *Group) []byte {
	dst = binary.AppendUvarint(binary.AppendUvarint(appendBytes(dst, g.Start), g.LastID), g.Boot)
	dst = binary.AppendUvarint(dst, uint64(len(g.Voters)))
	for _, v := range g.Voters {
		dst = binary.AppendUvarint(binary.AppendUvarint(binary.AppendUvarint(dst, v.ID), uint64(v.Node)), uint64(v.Disk))
	}
	return dst
}

// freshAfter reports whether g's voters are distinct, none above g's last ID, nor its Boot, and,
// when g follows old (ok), its last ID is no lower and each voter old's plan lacks is above old's
// last ID, and a plan that differs from old's names one: a plan of voters some earlier configuration
// had would let a stale report of that configuration complete it. Its Boot is old's once old handed
// out an ID, since a replica takes its boot state from it.
func (g *Group) freshAfter(old *Group, ok bool) bool {
	if g.Boot > g.LastID || ok && old.LastID != 0 && g.Boot != old.Boot {
		return false
	}
	fresh := false
	for i, v := range g.Voters {
		if v.ID == 0 || v.ID > g.LastID || slices.ContainsFunc(g.Voters[:i], func(o Replica) bool { return o.ID == v.ID }) {
			return false
		}
		if !ok || slices.ContainsFunc(old.Voters, func(o Replica) bool { return o.ID == v.ID }) {
			continue
		}
		if v.ID <= old.LastID {
			return false
		}
		fresh = true
	}
	return !ok || g.LastID >= old.LastID && (fresh || len(g.Voters) == len(old.Voters))
}

// decodeGroup decodes group id's entry; ErrMalformed for a start over MaxKey, a Boot or voter ID
// above the last one handed out, a voter ID repeated, or anything appendGroup would not write.
func decodeGroup(id uint64, b []byte) (Group, error) {
	d := decoder{b: b}
	g := Group{ID: id, Start: slices.Clone(d.bytes()), LastID: d.uvarint(), Boot: d.uvarint()}
	d.bad = d.bad || g.Boot > g.LastID
	n := d.uvarint()
	for i := uint64(0); i < n && !d.bad; i++ {
		v := Replica{ID: d.uvarint(), Node: uint32(d.uvarint()), Disk: uint32(d.uvarint())}
		if v.ID == 0 || v.ID > g.LastID || slices.ContainsFunc(g.Voters, func(o Replica) bool { return o.ID == v.ID }) {
			d.bad = true
		}
		g.Voters = append(g.Voters, v)
	}
	if d.bad || len(d.b) != 0 || len(g.Start) > MaxKey || !bytes.Equal(appendGroup(nil, &g), b) {
		return Group{}, ErrMalformed
	}
	return g, nil
}

func (s *ctlState) group(id uint64) (*Group, bool) {
	i := slices.IndexFunc(s.smap.Groups, func(g Group) bool { return g.ID == id })
	if i < 0 {
		return nil, false
	}
	return &s.smap.Groups[i], true
}

// topGroupName names, under the shard map's tag, the highest group ID a committed map held, so no
// later map names a dropped group's ID again: a node may still hold a replica of that group.
const topGroupName = "top"

// highestGroup is the highest group ID a committed map held.
func (s *ctlState) highestGroup() uint64 {
	top := s.topGroup
	for _, g := range s.smap.Groups {
		top = max(top, g.ID)
	}
	return top
}

// mapOps appends to ops the writes that take the committed shard map to n's, each entry it changes
// a plan of p, with the map's next version and highest group ID once anything changes.
func (c *Control) mapOps(ops []Op, n *ctlState, p *commit) ([]Op, error) {
	pre := len(ops)
	var err error
	for _, g := range n.smap.Groups {
		if old, ok := c.group(g.ID); !ok || !bytes.Equal(appendGroup(nil, old), appendGroup(nil, &g)) {
			p.plans = append(p.plans, g)
			if ops, err = putSplit(ops, groupKey(g.ID), appendGroup(nil, &g), groupLen(old)); err != nil {
				return ops, err
			}
		}
	}
	for _, g := range c.smap.Groups {
		if !slices.ContainsFunc(n.smap.Groups, func(o Group) bool { return o.ID == g.ID }) {
			k := groupKey(g.ID)
			ops = append(ops, DeleteRange(k, PrefixEnd(k)))
		}
	}
	n.smapV, n.topGroup = c.smapV, c.topGroup
	if len(ops) == pre {
		return ops, nil
	}
	n.smapV++
	ops = append(ops, Put(ctlKey(CtlShardMap, nil), bigEndian.AppendUint64(nil, n.smapV)))
	if n.topGroup = max(c.highestGroup(), n.highestGroup()); n.topGroup != c.topGroup {
		ops = append(ops, Put(ctlKey(CtlShardMap, []byte(topGroupName)), bigEndian.AppendUint64(nil, n.topGroup)))
	}
	return ops, nil
}
