package meta

import (
	"encoding/binary"
	"fmt"
	"slices"
)

// MaxFindings is how many findings an ExportCheck names; it counts the rest.
const MaxFindings = 100

// ExportCheck runs the auditor's metadata checks over an export's fs/ pairs, fed in any order:
// every directory entry names an inode that exists; each inode's link count matches the entries
// naming it, a directory's being 2 plus its subdirectories; each slot's byte counter matches the
// sizes of its regular files, and the shard's sum their total; no orphan entry names an inode an
// entry still names, and no purge entry frees bytes below its file's size. It holds a few words
// per inode and entry.
type ExportCheck struct {
	inodes  []checkedInode
	named   []fileAt
	subdirs []fileAt
	used    []checkedInode
	sums    []checkedInode
	orphans []fileAt
	purges  []purgeAt
	found   []string
	more    int
}

// fileAt is an inode of a volume, or with its sequence 0 a slot.
type fileAt struct {
	volume uint32
	inode  uint64
}

func (f fileAt) cmp(g fileAt) int {
	if f.volume != g.volume {
		return cmpUint(uint64(f.volume), uint64(g.volume))
	}
	return cmpUint(f.inode, g.inode)
}

func cmpUint(a, b uint64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// checkedInode is an inode's attributes the checks read, or a slot's byte counter in size.
type checkedInode struct {
	at                fileAt
	mode, nlink, size uint64
}

type purgeAt struct {
	at fileAt
	p  Purge
}

// Feed takes one pair; one that does not decode is a finding, unless its key is of a tag or lock
// mode this build never writes, which a later build may.
func (c *ExportCheck) Feed(key, value []byte) {
	if len(key) == 0 || key[0] != SpaceFS {
		return
	}
	var k Key
	if DecodeKey(key, &k) != nil {
		if !later(key) {
			c.find("key %x does not decode", key)
		}
		return
	}
	at := fileAt{k.Volume, k.Inode}
	switch k.Tag {
	case InodeAttr:
		var a Attr
		if DecodeAttr(value, &a) != nil {
			c.find("fs/%d/%s/a does not decode", k.Volume, inoName(k.Inode))
			return
		}
		c.inodes = append(c.inodes, checkedInode{at, a.Mode, a.Nlink, a.Size})
	case InodeEntry:
		inode, mode, err := DecodeEntry(value)
		if err != nil {
			c.find("fs/%d/%s/d/%q does not decode", k.Volume, inoName(k.Inode), k.Name)
			return
		}
		c.named = append(c.named, fileAt{k.Volume, inode})
		if mode == ModeDir {
			c.subdirs = append(c.subdirs, at)
		}
	case SlotUsed:
		if len(value) != 8 {
			c.find("fs/%d/%s/u does not decode", k.Volume, inoName(k.Inode))
			return
		}
		c.used = append(c.used, checkedInode{at: at, size: binary.BigEndian.Uint64(value)})
	case SlotSum:
		if len(value) != 8 {
			c.find("fs/%d/%s/s does not decode", k.Volume, inoName(k.Inode))
			return
		}
		c.sums = append(c.sums, checkedInode{at: fileAt{volume: k.Volume}, size: binary.BigEndian.Uint64(value)})
	case SlotOrphan:
		c.orphans = append(c.orphans, fileAt{k.Volume, k.ID})
	case SlotPurge:
		p, err := DecodePurge(value)
		if err != nil {
			c.find("fs/%d/%s/p/%s does not decode", k.Volume, inoName(k.Inode), inoName(k.ID))
			return
		}
		c.purges = append(c.purges, purgeAt{fileAt{k.Volume, k.ID}, p})
	}
}

// later reports whether key, which does not decode, is of a tag or lock mode this build never
// writes.
func later(key []byte) bool {
	h := heads[SpaceFS]
	if len(key) <= h {
		return false
	}
	tag := key[h]
	if layoutOf(SpaceFS, tag, 0) == bad && layoutOf(SpaceFS, tag, 1) == bad {
		return true
	}
	return tag == InodeLock && len(key) == h+1+sizes[lock] && key[h+1]&^LockFlock > LockFloorMode
}

// count is how many of sorted name at.
func count(sorted []fileAt, at fileAt) uint64 {
	i, _ := slices.BinarySearchFunc(sorted, at, fileAt.cmp)
	j := i
	for j < len(sorted) && sorted[j] == at {
		j++
	}
	return uint64(j - i)
}

// Findings runs the checks over what was fed and returns what they found, sorted, at most
// MaxFindings and then a line counting the rest; none when the metadata holds. Call it once.
func (c *ExportCheck) Findings() []string {
	byAt := func(a, b checkedInode) int { return a.at.cmp(b.at) }
	slices.SortFunc(c.inodes, byAt)
	slices.SortFunc(c.used, byAt)
	slices.SortFunc(c.named, fileAt.cmp)
	slices.SortFunc(c.subdirs, fileAt.cmp)
	inode := func(at fileAt) (checkedInode, bool) {
		i, ok := slices.BinarySearchFunc(c.inodes, checkedInode{at: at}, byAt)
		if !ok {
			return checkedInode{}, false
		}
		return c.inodes[i], true
	}
	for i := 0; i < len(c.named); {
		n := count(c.named, c.named[i])
		if _, ok := inode(c.named[i]); !ok {
			c.find("fs/%d/%s is named by %d entries and does not exist", c.named[i].volume, inoName(c.named[i].inode), n)
		}
		i += int(n)
	}
	var sizes []checkedInode
	for _, i := range c.inodes {
		want := count(c.named, i.at)
		if i.mode&ModeType == ModeDir {
			want = 2 + count(c.subdirs, i.at)
		}
		if i.nlink != want {
			c.find("fs/%d/%s has link count %d, its entries make it %d", i.at.volume, inoName(i.at.inode), i.nlink, want)
		}
		slot := fileAt{i.at.volume, i.at.inode &^ seqMask}
		if n := len(sizes); n == 0 || sizes[n-1].at != slot {
			sizes = append(sizes, checkedInode{at: slot})
		}
		if i.mode&ModeType == ModeFile {
			sizes[len(sizes)-1].size += i.size
		}
	}
	for _, u := range c.used {
		if _, ok := slices.BinarySearchFunc(sizes, u, byAt); !ok && u.size != 0 {
			c.find("fs/%d slot %d counts %d bytes, its files hold 0", u.at.volume, u.at.inode>>SeqBits, u.size)
		}
	}
	for _, s := range sizes {
		var counted uint64
		if i, ok := slices.BinarySearchFunc(c.used, s, byAt); ok {
			counted = c.used[i].size
		}
		if counted != s.size {
			c.find("fs/%d slot %d counts %d bytes, its files hold %d", s.at.volume, s.at.inode>>SeqBits, counted, s.size)
		}
	}
	for _, at := range c.orphans {
		if n := count(c.named, at); n != 0 {
			c.find("fs/%d/%s is an orphan and %d entries name it", at.volume, inoName(at.inode), n)
		}
	}
	var totals []checkedInode
	for _, u := range c.used {
		if n := len(totals); n == 0 || totals[n-1].at.volume != u.at.volume {
			totals = append(totals, checkedInode{at: fileAt{volume: u.at.volume}})
		}
		totals[len(totals)-1].size += u.size
	}
	slices.SortFunc(c.sums, byAt)
	size := func(in []checkedInode, at fileAt) (uint64, bool) {
		if i, ok := slices.BinarySearchFunc(in, checkedInode{at: at}, byAt); ok {
			return in[i].size, true
		}
		return 0, false
	}
	for _, t := range totals {
		if s, _ := size(c.sums, t.at); s != t.size {
			c.find("fs/%d sums %d bytes, its slots count %d", t.at.volume, s, t.size)
		}
	}
	for _, s := range c.sums {
		if _, ok := size(totals, s.at); !ok && s.size != 0 {
			c.find("fs/%d sums %d bytes, its slots count 0", s.at.volume, s.size)
		}
	}
	for _, p := range c.purges {
		if i, ok := inode(p.at); ok && p.p.Start < i.size {
			c.find("fs/%d/%s's purge entry frees from byte %d, below its size %d", p.at.volume, inoName(p.at.inode), p.p.Start, i.size)
		}
	}
	slices.Sort(c.found)
	if c.more > 0 {
		return append(c.found, fmt.Sprintf("and %d more", c.more))
	}
	return c.found
}

func (c *ExportCheck) find(format string, args ...any) {
	if len(c.found) == MaxFindings {
		c.more++
		return
	}
	c.found = append(c.found, fmt.Sprintf(format, args...))
}

// inoName writes an inode ID as slot:sequence, as the design's key paths do.
func inoName(inode uint64) string { return fmt.Sprintf("%d:%d", inode>>SeqBits, inode&seqMask) }
