package meta

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"

	"go.etcd.io/raft/v3/raftpb"

	"github.com/nvcnvn/rock-solid/internal/lsm"
)

var zeros [MaxValue]byte

// minPiece is the smallest run piece a shard's tree takes: one holding a key of MaxKey with a value of MaxValue.
const minPiece = 4 << 10

// State is a shard's state machine: its LSM tree and the index of the last entry applied to it.
type State struct {
	tree    *lsm.Tree
	applied uint64
	it      lsm.Iter
	val     []byte
	rec     []byte
	mk      []byte
	keys    [][]byte
	hk      [len(haltedPrefix) + 8]byte
	chk     stateCheck
	plant   statePlants
	// views are the exports' open views.
	views []exportView
}

// statePlants are bugs a test plants: a replay record ignored, a failed check that is not final
// stored as the request's result, a restore from runs that takes the base for the applied index,
// an Update that sets where it should bump, as another release might apply it, and records dropped
// with no mark kept of how far (the replay model's neg-no-mark).
type statePlants struct {
	replayIgnored, nonFinalStored, appliedIsBase, bumpAsSet, noMark bool
}

// PlantNoMark plants a state that keeps no mark of the records it drops, for the runs of other packages.
func (s *State) PlantNoMark() { s.plant.noMark = true }

// markKey holds the index applied and the log's base in key space 0, which no Txn, scan or
// snapshot reaches, so the runs a checkpoint flushes carry them; userStart is the first key a Txn
// may name. Under haltedPrefix, also in key space 0, is a key for each replica a verdict halted,
// which snapshots carry too, so a leader restored from one still counts it (compare.go).
var (
	markKey      = []byte{0}
	haltedPrefix = [...]byte{0, 1}
	userStart    = []byte{SpaceCtl}
)

// markBytes is a mark's index applied, base index and base term; the base's configuration follows.
const markBytes = 24

// Mark records in the tree the index applied and base, the index, term and configuration of the
// log's last compaction, so the next flush carries them.
func (s *State) Mark(base raftpb.SnapshotMetadata) {
	s.rec = binary.BigEndian.AppendUint64(s.rec[:0], s.applied)
	s.rec = binary.BigEndian.AppendUint64(s.rec, base.Index)
	s.rec = binary.BigEndian.AppendUint64(s.rec, base.Term)
	cs, err := base.ConfState.Marshal()
	if err != nil {
		panic(fmt.Sprintf("meta: a configuration does not encode: %v", err))
	}
	s.rec = append(s.rec, cs...)
	if v, ok := s.tree.Get(markKey); !ok || !bytes.Equal(v, s.rec) {
		must(s.tree.Put(markKey, s.rec))
	}
}

// Loaded takes the index applied from the mark in the runs loaded into the tree, and returns the
// base it records; ErrMalformed for runs that hold no mark.
func (s *State) Loaded() (raftpb.SnapshotMetadata, error) {
	var md raftpb.SnapshotMetadata
	v, ok := s.tree.Get(markKey)
	if !ok || len(v) < markBytes || md.ConfState.Unmarshal(v[markBytes:]) != nil {
		return md, ErrMalformed
	}
	md.Index, md.Term = binary.BigEndian.Uint64(v[8:]), binary.BigEndian.Uint64(v[16:])
	if s.applied = binary.BigEndian.Uint64(v); s.applied < md.Index {
		return md, ErrMalformed
	}
	if s.plant.appliedIsBase {
		s.applied = md.Index
	}
	return md, nil
}

// NewState is an empty state at index applied.
func NewState(cfg lsm.Config, applied uint64) (*State, error) {
	if cfg.MaxPiece < minPiece {
		return nil, lsm.ErrBadConfig
	}
	tree, err := lsm.New(cfg)
	if err != nil {
		return nil, err
	}
	return &State{tree: tree, applied: applied}, nil
}

// Tree is the state's LSM tree.
func (s *State) Tree() *lsm.Tree { return s.tree }

// Close gives the tree's page slabs back; the state may not be used after.
func (s *State) Close() {
	s.closeViews()
	s.endCheck()
	s.tree.Close()
}

// Applied is the index of the last entry applied.
func (s *State) Applied() uint64 { return s.applied }

// ErrForgotten refuses a request below the oldest its mount named in the slot since: a late copy of
// one whose answer was heard, its record dropped.
var ErrForgotten = errors.New("meta: a late copy of a request answered before")

// Apply evaluates t, which passed Check, into r, whose slices it reuses; ErrMalformed when t's
// replay key holds no record, and ErrForgotten when its record was dropped.
func (s *State) Apply(t *Txn, r *Result) error {
	// A replay record found answers the request and nothing changes. Otherwise every check runs
	// against the state before t, then, if all pass, every write in list order; the mount's
	// records below Oldest are dropped, the mark they went below kept in their place, and the
	// result is stored under the replay key when final.
	// A client can write any key, so a replay key may hold a value that is no record.
	mark := uint64(0)
	if t.Replay != nil && !s.plant.replayIgnored {
		if v, ok := s.tree.Get(t.Replay); ok {
			return decodeRecord(v, r)
		}
		var ok bool
		if mark, ok = s.heard(t.Replay); !ok {
			return ErrMalformed
		}
		if binary.BigEndian.Uint64(t.Replay[len(t.Replay)-requestBytes:]) < mark {
			r.FailedCheck, r.Actual, r.Updated, r.Replayed = -1, nil, r.Updated[:0], false
			return ErrForgotten
		}
	}
	r.FailedCheck, r.Actual, r.Updated, r.Replayed = -1, nil, r.Updated[:0], false
	final := true
	for i := range t.Ops {
		if op := &t.Ops[i]; (op.Kind == OpCheck || op.Kind == OpCheckEmpty || op.Kind == OpCheckField) && !s.check(op, r) {
			r.FailedCheck, final = i, op.Final || s.plant.nonFinalStored
			break
		}
	}
	if r.FailedCheck < 0 {
		for i := range t.Ops {
			s.write(&t.Ops[i], r)
		}
	}
	if t.Replay == nil {
		return nil
	}
	if t.Oldest > mark {
		end := binary.BigEndian.AppendUint64(append(s.rec[:0], t.Replay[:len(t.Replay)-requestBytes]...), t.Oldest)
		must(s.tree.DeleteRange(end[:len(end)-requestBytes], end))
		s.rec = end
		if !s.plant.noMark {
			must(s.tree.Put(s.heardKey(t.Replay), end[len(end)-requestBytes:]))
		}
	}
	if final {
		s.rec = appendRecord(s.rec[:0], r)
		must(s.tree.Put(t.Replay, s.rec))
	}
	return nil
}

// heardKey is where the mark of the records beside replay key k is, under request 0, which no mount
// sends: the oldest request a Txn applied in the slot named, below which its mount heard every answer.
func (s *State) heardKey(k []byte) []byte {
	s.mk = append(append(s.mk[:0], k[:len(k)-requestBytes]...), zeros[:requestBytes]...)
	return s.mk
}

// heard is the mark beside replay key k, 0 for none; false for a value that is none.
func (s *State) heard(k []byte) (uint64, bool) {
	v, ok := s.tree.Get(s.heardKey(k))
	if !ok {
		return 0, true
	}
	if len(v) != requestBytes {
		return 0, false
	}
	return binary.BigEndian.Uint64(v), true
}

// check evaluates a Check, CheckEmpty or CheckField, and on a failed Check or CheckField sets r's Actual to the key's value.
func (s *State) check(op *Op, r *Result) bool {
	if op.Kind == OpCheckEmpty {
		s.tree.Iter(&s.it)
		s.it.SetUpperBound(op.End)
		return !s.it.SeekGE(op.Key)
	}
	v, ok := s.tree.Get(op.Key)
	if op.Kind == OpCheckField && ok && len(v) >= int(op.Off)+fieldBytes && binary.BigEndian.Uint64(v[op.Off:]) == op.N {
		return true
	}
	if op.Kind == OpCheck && ok == !op.Absent && (!ok || bytes.Equal(v, op.Value)) {
		return true
	}
	if ok {
		if r.buf == nil {
			r.buf = make([]byte, 0, len(v))
		}
		r.buf = append(r.buf[:0], v...)
		r.Actual = r.buf
	}
	return false
}

func (s *State) write(op *Op, r *Result) {
	switch op.Kind {
	case OpPut:
		must(s.tree.Put(op.Key, op.Value))
	case OpDelete:
		must(s.tree.Delete(op.Key))
	case OpDeleteRange:
		must(s.tree.DeleteRange(op.Key, op.End))
	case OpUpdate:
		v, _ := s.tree.Get(op.Key)
		s.val = append(s.val[:0], v...)
		if end := int(op.Off) + fieldBytes; len(s.val) < end {
			s.val = append(s.val, zeros[:end-len(s.val)]...)
		}
		field := s.val[op.Off : op.Off+fieldBytes]
		cur := binary.BigEndian.Uint64(field)
		next := op.N
		switch op.Mode {
		case Add:
			next = cur + op.N
		case Bump:
			if s.plant.bumpAsSet {
				break
			}
			next = max(op.N, cur+1)
			if cur == 1<<64-1 {
				next = cur
			}
		}
		binary.BigEndian.PutUint64(field, next)
		r.Updated = append(r.Updated, next)
		must(s.tree.Put(op.Key, s.val))
	}
}

// must panics on a tree write's error: every Txn applied passed Check, which keeps its writes within the tree's limits.
func must(err error) {
	if err != nil {
		panic(fmt.Sprintf("meta: a checked Txn's write failed: %v", err))
	}
}

// KV is a key and its value.
type KV struct {
	Key, Value []byte
}

// ScanResult is a Scan's reply, which the caller reuses: its KVs alias its own buffer.
type ScanResult struct {
	KVs []KV
	// More reports that the scan stopped at its limit or at MaxScanBytes with keys left in its range.
	More bool
	buf  []byte
}

// Scan reads [start, end), a nil end the rest of the key space, into r: at most limit keys and MaxScanBytes of keys and values.
func (s *State) Scan(start, end []byte, limit int, r *ScanResult) error {
	// A caller resumes with start = last key + 0x00, so a bound may be MaxKey + 1 bytes.
	if limit < 1 {
		return ErrLimit
	}
	if len(start) > MaxKey+1 || len(end) > MaxKey+1 {
		return ErrTooLarge
	}
	r.KVs, r.More, r.buf = r.KVs[:0], false, r.buf[:0]
	if bytes.Compare(start, userStart) < 0 {
		start = userStart
	}
	if end != nil && bytes.Compare(start, end) >= 0 {
		return nil
	}
	s.tree.Iter(&s.it)
	s.it.SetUpperBound(end)
	for ok := s.it.SeekGE(start); ok; ok = s.it.Next() {
		k, v := s.it.Key(), s.it.Value()
		if len(r.KVs) == limit || len(r.buf)+len(k)+len(v) > MaxScanBytes {
			r.More = true
			break
		}
		// Once the buffer grows, the earlier KVs stay in the old array, which nothing writes again.
		off := len(r.buf)
		r.buf = append(append(r.buf, k...), v...)
		kl, n := off+len(k), len(r.buf)
		r.KVs = append(r.KVs, KV{Key: r.buf[off:kl:kl], Value: r.buf[kl:n:n]})
	}
	return nil
}

// PrefixEnd is the first key above every key with prefix p, or nil when there is none.
func PrefixEnd(p []byte) []byte {
	for i := len(p) - 1; i >= 0; i-- {
		if p[i] != 0xff {
			end := append([]byte(nil), p[:i+1]...)
			end[i]++
			return end
		}
	}
	return nil
}

// Snapshot data is a format byte, then each key and its value in key order, each a uvarint length and its bytes.
const snapshotFormat = 1

// SnapshotData is the state's contents at index, which must be the index last applied.
func (s *State) SnapshotData(index uint64) []byte {
	if index != s.applied {
		panic(fmt.Sprintf("meta: snapshot asked at index %d with index %d applied", index, s.applied))
	}
	data := []byte{snapshotFormat}
	s.tree.Iter(&s.it)
	s.it.SetUpperBound(nil)
	for ok := s.it.SeekGE(haltedPrefix[:]); ok; ok = s.it.Next() {
		data = appendBytes(appendBytes(data, s.it.Key()), s.it.Value())
	}
	return data
}

// haltByVerdict records that the verdict at index halted replica id.
func (s *State) haltByVerdict(id, index uint64) {
	must(s.tree.Put(s.haltedKey(id), binary.BigEndian.AppendUint64(nil, index)))
}

// haltedByVerdict is the index of the verdict that halted replica id, or 0.
func (s *State) haltedByVerdict(id uint64) uint64 {
	if v, ok := s.tree.Get(s.haltedKey(id)); ok {
		return binary.BigEndian.Uint64(v)
	}
	return 0
}

func (s *State) haltedKey(id uint64) []byte {
	return binary.BigEndian.AppendUint64(append(s.hk[:0], haltedPrefix[:]...), id)
}

// CheckSnapshot reports whether data is snapshot data a state restores: keys ascending and within the limits.
func CheckSnapshot(data []byte) bool {
	return walkSnapshot(data, nil) == nil
}

// Restore replaces the state with snapshot data at index; data that does not restore leaves the
// state as it was. The keys change in place, so the tree's runs and a flush running stay.
func (s *State) Restore(index uint64, data []byte) error {
	if err := walkSnapshot(data, nil); err != nil {
		return err
	}
	s.keys = s.keys[:0]
	s.tree.Iter(&s.it)
	s.it.SetUpperBound(nil)
	for ok := s.it.SeekGE(haltedPrefix[:]); ok; ok = s.it.Next() {
		s.keys = append(s.keys, append([]byte(nil), s.it.Key()...))
	}
	for _, k := range s.keys {
		must(s.tree.Delete(k))
	}
	must(walkSnapshot(data, s.tree))
	s.applied = index
	return nil
}

// walkSnapshot checks snapshot data and puts each of its keys into tree, if not nil.
func walkSnapshot(data []byte, tree *lsm.Tree) error {
	if len(data) == 0 || data[0] != snapshotFormat {
		return ErrMalformed
	}
	d := decoder{b: data[1:]}
	var prev []byte
	for first := true; len(d.b) > 0; first = false {
		k, v := d.bytes(), d.bytes()
		if d.bad || len(k) > MaxKey || len(v) > MaxValue || bytes.Compare(k, userStart) < 0 && !(bytes.HasPrefix(k, haltedPrefix[:]) && len(k) == len(haltedPrefix)+8 && len(v) == 8) || !first && bytes.Compare(prev, k) >= 0 {
			return ErrMalformed
		}
		if tree != nil {
			if err := tree.Put(k, v); err != nil {
				return err
			}
		}
		prev = k
	}
	return nil
}
