package meta

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// ErrNodesReport refuses a restore while a node still reports: a replica of a group the restore
// drops runs on until its node stops, and its purger would free chunks the restored metadata names.
var ErrNodesReport = errors.New("meta: nodes still report to the control plane; stop every storage node and client first")

// ErrNewLeader refuses a restore while the leader is too new to have heard from every node that runs.
var ErrNewLeader = errors.New("meta: this control-plane leader is new, and has yet to hear which storage nodes run; keep every storage node and client stopped")

// RestoreGroups stages the shard map with each data group replaced by a new, empty one over the same
// range, under an ID past every one a committed map held, with no voters, so placement boots it
// as the first data group, and which serve nobody until loaded (Load); it returns the highest of
// those IDs, or above when that is higher. It refuses with ErrNodesReport while a node was heard
// within NodeDownAfter, as of the last begin, or a client session is not fenced, since a paused
// client that came back under it would go on holding files and locks the restored group does not
// know; with ErrNewLeader while nodes may still talk to the leader before this one; and past MaxGeneration.
func (c *Control) RestoreGroups(above uint64) (uint64, error) {
	if len(c.nodes) > 0 {
		return 0, fmt.Errorf("%w: %d heard within node_down_after", ErrNodesReport, len(c.nodes))
	}
	if left := max(c.grace.Boot-min(c.grace.Boot, c.now), c.grace.Raw-min(c.grace.Raw, c.seen.Raw)); left > 0 {
		return 0, fmt.Errorf("%w: ask again in %d s", ErrNewLeader, (left+999_999)/1_000_000)
	}
	live := 0
	for _, e := range c.sess.Sessions {
		if e.Fenced == 0 {
			live++
		}
	}
	if live > 0 {
		return 0, fmt.Errorf("%w: %d client sessions not fenced yet, which each is once its client has been silent for session_lease", ErrNodesReport, live)
	}
	if len(c.smap.Groups) < 2 {
		return 0, errors.New("meta: the shard map has no data group to restore")
	}
	top := max(c.highestGroup(), above)
	if err := generationLeft(top - c.smap.Groups[0].ID); err != nil {
		return 0, err
	}
	m := ShardMap{Groups: []Group{c.smap.Groups[0]}}
	for i, g := range c.smap.Groups[1:] {
		m.Groups = append(m.Groups, Group{ID: top + 1 + uint64(i), Start: g.Start})
	}
	if err := c.SetShardMap(&m); err != nil {
		return 0, err
	}
	c.lists = nil
	return top, nil
}

// restores reports whether the staged map is a restore's, from when it is staged until the leader has
// read that it committed, a lost answer included. Meanwhile no node's report lists a volume as being
// deleted: its name may come from a replica the restore drops, which the committed map cannot tell yet.
func (c *Control) restores() bool {
	return c.stagedMap != nil && c.stagedMap.Generation() != c.smap.Generation()
}

// endDeletions appends to ops, for the Txn that commits a restore's map, the end of every volume
// deletion the session table lists, in a new version of it: the restored metadata says which
// volumes are being deleted, and its groups' leaders name those again.
func (c *Control) endDeletions(ops []Op, n *ctlState, p *commit) []Op {
	if !c.restores() || len(c.sess.Deleting) == 0 || c.plant.restoreKeepsListing {
		return ops
	}
	n.sess.Version, n.sess.Deleting, p.push = c.sess.Version+1, nil, true
	k := ctlKey(CtlDeleting, nil)
	ops = append(ops, guard(sessionKey(0), c.sess.Next != 0, appendSessionHead(nil, &c.sess)), DeleteRange(k, PrefixEnd(k)))
	if n.sess.Next != 0 {
		ops = append(ops, Put(sessionKey(0), appendSessionHead(nil, &n.sess)))
	}
	return ops
}

// restored reports whether the committed map holds only data groups past top, which a restore
// that returned top committed.
func (c *Control) restored(top uint64) bool {
	for _, g := range c.smap.Groups[1:] {
		if g.ID <= top {
			return false
		}
	}
	return true
}

// Every ID a counter hands out names its generation, in the high bits of an inode's sequence
// number and of a volume ID: 0 until the first metadata restore, then a higher one at each. An
// export holds the counters as they were, so a restore moves each into a generation of its own,
// past every ID handed out since. The free-slot counter holds its generation above its slot, for
// a fresh slot's sequence numbers, since a slot may be handed out again.
const (
	genBits        = 6
	seqGenShift    = SeqBits - genBits
	freeGenShift   = 32
	volumeGenShift = 32 - genBits

	// MaxGeneration is the last generation, and so the most metadata restores of one cluster.
	MaxGeneration = 1<<genBits - 1
)

// Generation is the generation the IDs of the groups m names are in: how far the first data
// group's ID is past the one it had at first boot, since every restore takes a higher one.
func (m *ShardMap) Generation() uint64 {
	if len(m.Groups) < 2 || m.Groups[1].ID <= m.Groups[0].ID {
		return 0
	}
	return m.Groups[1].ID - m.Groups[0].ID - 1
}

// RestoreAbove is the group ID the groups of a restore over m must be above for their generation to
// be at least lowest, the highest RestoreGeneration of the export's pairs, 0 when the next group ID
// is; it refuses a restore past MaxGeneration.
func (m *ShardMap) RestoreAbove(lowest uint64) (uint64, error) {
	if len(m.Groups) == 0 {
		return 0, errors.New("meta: the control plane has no shard map to restore")
	}
	ctl, top := m.Groups[0].ID, uint64(0)
	for _, g := range m.Groups {
		top = max(top, g.ID)
	}
	if err := generationLeft(max(lowest, top-ctl)); err != nil {
		return 0, err
	}
	if lowest <= top-ctl {
		return 0, nil
	}
	return ctl + lowest, nil
}

func generationLeft(gen uint64) error {
	if gen > MaxGeneration {
		return fmt.Errorf("meta: this restore would be generation %d of the cluster's file numbers and volume IDs, which hold %d: restoring would hand out IDs of lost files again", gen, MaxGeneration)
	}
	return nil
}

// genShift is where the ID counter at key holds its generation; false for a key that is none.
func genShift(key []byte) (uint, bool) {
	var k Key
	switch {
	case DecodeKey(key, &k) != nil:
	case k.Space == SpaceFS && k.Tag == SlotNext:
		return seqGenShift, true
	case k.Space == SpaceFS && k.Tag == SlotFree:
		return freeGenShift, true
	case k.Space == SpaceVolume && k.Tag == VolumeRecord && k.Volume == 0:
		return volumeGenShift, true
	}
	return 0, false
}

// RestoreGeneration is the lowest generation a restore may load an export's pair in, 0 for a pair
// that is no ID counter: past every ID the counter handed out since the export, if those were
// fewer than half a generation holds.
func RestoreGeneration(key, value []byte) (uint64, error) {
	shift, ok := genShift(key)
	switch {
	case !ok:
		return 0, nil
	case len(value) != 8:
		return 0, fmt.Errorf("meta: the ID counter at key %x holds %d bytes, not 8", key, len(value))
	}
	return (binary.BigEndian.Uint64(value)>>(shift-1)+1)>>1 + 1, nil
}

// RestoreValue is the value a restore in generation gen loads for an export's pair: value, or for
// an ID counter its first ID in gen, and for a file's attributes the allocation that holds every
// chunk below its size. The file's chunks are as they are now, and one its export knew as a hole may
// have been written since.
func RestoreValue(key, value []byte, gen uint64) []byte {
	shift, ok := genShift(key)
	if !ok {
		var k Key
		if DecodeKey(key, &k) == nil && k.Space == SpaceFS && k.Tag == InodeAttr {
			return restoreAttr(value)
		}
		return value
	}
	next := gen << shift
	if shift == freeGenShift {
		next |= uint64(binary.BigEndian.Uint32(value[4:]))
	}
	return binary.BigEndian.AppendUint64(nil, next)
}

func restoreAttr(value []byte) []byte {
	var a Attr
	if DecodeAttr(value, &a) != nil || a.Mode&ModeType != ModeFile || a.Size == 0 || a.Holds(0, Chunks(a.Size)-1) {
		return value
	}
	end := Chunks(a.Size)
	a.AllocEnd, a.HoleLo = max(a.AllocEnd, end), max(a.HoleLo, end)
	if a.HoleLo >= a.HoleHi {
		a.HoleLo, a.HoleHi = 0, 0
	}
	return AppendAttr(nil, &a)
}

// RestoredVolume reports whether volume was handed out before the restore that made generation gen.
func RestoredVolume(volume uint32, gen uint64) bool { return uint64(volume)>>volumeGenShift < gen }

// RestoredFile reports whether inode of volume was handed out before the restore that made generation
// gen: never in a volume made since, whose own counters start in generation 0.
func RestoredFile(volume uint32, inode, gen uint64) bool {
	return RestoredVolume(volume, gen) && inode&seqMask>>seqGenShift < gen
}

// VolumeCounter is the volume ID counter's pair as a restore in generation gen loads it, which an
// export from before the first volume lacks.
func VolumeCounter(gen uint64) KV {
	key, _ := AppendKey(nil, &Key{Space: SpaceVolume, Tag: VolumeRecord})
	return KV{Key: key, Value: RestoreValue(key, nil, gen)}
}

// Load is one restore's load of a group it made, under a number the restore drew. Until its End
// applies, the group's leader refuses all but the load's own Txns as a replica that does not lead
// would, which every client takes for "not now": no session, file, volume or purge starts from a
// group that is empty or half loaded. A load cut off leaves the group so; a restore run again
// makes new groups.
type Load uint64

var loadKey, _ = AppendKey(nil, &Key{Space: SpaceVolume, Tag: VolumeLoad})

// loadEnded is the load key's value once the load ended, shorter than any Load's.
var loadEnded = []byte{1}

func (l Load) value() []byte { return binary.BigEndian.AppendUint64(nil, uint64(l)) }

// Begin claims the group for the load; Began reads its answer.
func (l Load) Begin() Txn {
	return Txn{Ops: []Op{CheckAbsent(loadKey, false), Put(loadKey, l.value())}}
}

// Began reports whether the group is l's, by this Begin or the same one sent before: not another
// restore's that runs at once.
func (l Load) Began(r *Result) bool { return r.FailedCheck == -1 || bytes.Equal(r.Actual, l.value()) }

// Check goes first in each Txn of the load, so that one sent again after the load ended changes nothing.
func (l Load) Check() Op { return Check(loadKey, l.value(), false) }

// End opens the group, loaded whole; Ended reads its answer.
func (l Load) End() Txn { return Txn{Ops: []Op{l.Check(), Put(loadKey, loadEnded)}} }

// Ended reports whether the group is open, by this End or the same one sent before.
func (l Load) Ended(r *Result) bool { return r.FailedCheck == -1 || bytes.Equal(r.Actual, loadEnded) }

// IsLoadKey reports whether key is the record of a group's load, which a restore of an export that
// holds it leaves out.
func IsLoadKey(key []byte) bool { return bytes.Equal(key, loadKey) }

// loads reports whether t is a load's.
func loads(t *Txn) bool { return len(t.Ops) > 0 && IsLoadKey(t.Ops[0].Key) }

// unloaded reports whether the state, of a group a restore made, is not loaded whole: it holds
// nothing, or a load that has not ended. One an older build's restore loaded holds pairs and no load.
func (s *State) unloaded() bool {
	if v, ok := s.tree.Get(loadKey); ok {
		return !bytes.Equal(v, loadEnded)
	}
	s.tree.Iter(&s.it)
	s.it.SetUpperBound(nil)
	return !s.it.SeekGE(userStart)
}

// FreeLostFile has the purger free p of a file a restore lost, as its unlink would have: the ops hold
// only while the volume has no such inode and no purge entry for it.
func FreeLostFile(volume uint32, inode uint64, p Purge) [3]Op {
	attr, _ := AppendKey(nil, &Key{Space: SpaceFS, Volume: volume, Inode: inode, Tag: InodeAttr})
	entry, _ := AppendKey(nil, &Key{Space: SpaceFS, Volume: volume, Inode: uint64(slotOf(inode)) << SeqBits, Tag: SlotPurge, ID: inode})
	return [3]Op{CheckAbsent(attr, false), CheckAbsent(entry, false), Put(entry, AppendPurge(nil, p))}
}

// FreeLostVolume has every disk sweep a volume of pool that a restore lost, as its deletion would
// have: the ops hold only while it has no record.
func FreeLostVolume(volume uint32, pool core.PoolID) [2]Op {
	key, _ := AppendKey(nil, &Key{Space: SpaceVolume, Volume: volume, Tag: VolumeRecord})
	return [2]Op{CheckAbsent(key, false), Put(key, AppendVolume(nil, &Volume{Pool: pool, Deleting: true}))}
}
