package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// reviewOldAppend and reviewOldDecode are AppendPeering and DecodePeering at 8d91c2418, the build before pages.
func reviewOldAppend(dst []byte, p *Peering) []byte {
	dst = le.AppendUint32(le.AppendUint32(appendPG(appendHead(dst, p.Kind, p.ID), &p.PG), p.Disk), p.Decided)
	if p.Kind == KindPeerReply || p.Kind == KindPersist {
		dst = le.AppendUint64(dst, p.Run)
	}
	dst = le.AppendUint32(appendBool(dst, p.Lost), uint32(len(p.Chunks)))
	for _, c := range p.Chunks {
		dst = le.AppendUint64(le.AppendUint64(c.Chunk.AppendTo(dst), c.Whole), c.Logged)
		f := byte(0)
		if c.Listed {
			f |= peerListed
		}
		if c.Full {
			f |= peerFull
		}
		if c.Empty {
			f |= peerEmpty
		}
		dst = le.AppendUint64(le.AppendUint64(append(dst, f), c.Kept), c.Doubt)
	}
	return appendChunkVersions(appendChunkVersions(dst, p.Missing), p.Images)
}

func reviewOldDecode(b []byte, data int, p *Peering) error {
	r, err := open(b, data, KindPeer, KindPeerReply, KindPersist, KindPersistAck)
	p.Kind, p.ID = r.kind, r.id
	p.PG = r.pg()
	p.Disk, p.Decided, p.Run = r.u32(), r.u32(), 0
	if p.Kind == KindPeerReply || p.Kind == KindPersist {
		p.Run = r.u64()
		r.bad = r.bad || p.Run == 0
	}
	p.Lost = r.bool()
	p.Chunks = p.Chunks[:0]
	for n := r.count(chunkPeerSize); n > 0; n-- {
		c := ChunkPeer{Chunk: r.chunk(), Whole: r.u64(), Logged: r.u64()}
		f := r.u8()
		c.Listed, c.Full, c.Empty, c.Kept, c.Doubt = f&peerListed != 0, f&peerFull != 0, f&peerEmpty != 0, r.u64(), r.u64()
		if f > peerListed|peerFull|peerEmpty || !validVersion(c.Kept) || !c.Listed && c.Kept != 0 || !validVersion(c.Whole) || !validVersion(c.Logged) || !validVersion(c.Doubt) {
			r.bad = true
		}
		p.Chunks = append(p.Chunks, c)
	}
	p.Missing = r.chunkVersions(p.Missing[:0])
	p.Images = r.chunkVersions(p.Images[:0])
	if p.Disk == 0 || p.Kind != KindPeerReply && (len(p.Chunks) > 0 || p.Lost) || p.Kind != KindPersist && len(p.Missing) > 0 ||
		p.Kind != KindPeerReply && p.Kind != KindPersist && len(p.Images) > 0 ||
		p.Decided != 0 && p.Kind != KindPeerReply && p.Kind != KindPersistAck {
		r.bad = true
	}
	return r.done(err)
}

// reviewFrame pads a frame too long to go inline with zeros to a block, as Attach does.
func reviewFrame(b []byte) []byte {
	if n := len(b); n > core.MaxInlineMsg {
		b = append(b, make([]byte, (core.BlockSize-n%core.BlockSize)%core.BlockSize)...)
	}
	return b
}

func reviewPeering(r *core.Rand) Peering {
	n := func(k uint64) uint64 { return r.Below(k) }
	id := func() core.ChunkID {
		return core.ChunkID{Volume: 1, Inode: core.InodeID(n(4)), Index: uint32(n(3))}
	}
	cvs := func() (out []ChunkVersion) {
		for range n(4) {
			out = append(out, ChunkVersion{Chunk: id(), Version: MakeVersion(1, uint32(1+n(3)))})
		}
		return out
	}
	p := Peering{Kind: []Kind{KindPeer, KindPeerReply, KindPersist, KindPersistAck}[n(4)], ID: core.RequestID(1 + n(3)), Disk: uint32(1 + n(3)),
		PG: PGFields{Epoch: 1 + n(3), PG: core.PGID{Pool: 1, Index: uint32(n(4))}, Interval: uint32(1 + n(4))}}
	switch p.Kind {
	case KindPeerReply:
		p.Run, p.Lost, p.Decided, p.Images = 1+n(3), n(2) == 0, uint32(n(3)), cvs()
		for range n(5) {
			p.Chunks = append(p.Chunks, ChunkPeer{Chunk: id(), Whole: MakeVersion(1, 1), Logged: MakeVersion(1, uint32(1+n(3)))})
		}
		p.Last = n(2) == 0
	case KindPersist:
		p.Run, p.Missing, p.Images, p.Last = 1+n(3), cvs(), cvs(), n(2) == 0
	case KindPersistAck:
		if p.Decided = uint32(n(3)); p.Decided == 0 {
			p.More = n(2) == 0
		}
	case KindPeer:
		p.After = id()
	}
	p.Page = uint32(n(3))
	return p
}

// No peering message of one build decodes on the other, so between two builds no PG peers, and each side counts a frame
// it could not decode under the message's kind, which status shows.
func TestReviewNoPeeringMessageDecodesAcrossTheTwoBuilds(t *testing.T) {
	r := core.NewRand(1)
	var toNew, toOld [kindEnd]int
	const n = 1_000_000
	for range n {
		p := reviewPeering(r)
		var q Peering
		old, cur := reviewFrame(reviewOldAppend(nil, &p)), reviewFrame(AppendPeering(nil, &p))
		if err1, err2 := reviewOldDecode(old, 0, &q), DecodePeering(cur, 0, &q); err1 != nil || err2 != nil {
			t.Fatalf("not a legal message: %v, %v: %+v", err1, err2, p)
		}
		if DecodePeering(old, 0, &q) == nil {
			if toNew[p.Kind]++; toNew[p.Kind] == 1 {
				t.Errorf("old %s read by the new build as %+v from %+v", p.Kind.Name(), q, p)
			}
		}
		if reviewOldDecode(cur, 0, &q) == nil {
			if toOld[p.Kind]++; toOld[p.Kind] == 1 {
				t.Errorf("new %s read by the old build as %+v from %+v", p.Kind.Name(), q, p)
			}
		}
	}
	t.Logf("%d messages; decoded by the other build, by kind: old to new %v, new to old %v", n, toNew, toOld)
}
