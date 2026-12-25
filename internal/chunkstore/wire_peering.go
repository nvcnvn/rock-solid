package chunkstore

import "github.com/nvcnvn/rock-solid/internal/core"

// peeringLost, peeringLast and peeringMore are a Peering's flags, in the byte that carried Lost alone, and its Stood from bit peeringStood up.
const (
	peeringLost = 1 << iota
	peeringLast
	peeringMore
	peeringStood = iota
)

func peeringFlags(p *Peering) byte {
	f := byte(p.Stood) << peeringStood
	if p.Lost {
		f |= peeringLost
	}
	if p.Last {
		f |= peeringLast
	}
	if p.More {
		f |= peeringMore
	}
	return f
}

// AppendPeering appends p's frame.
func AppendPeering(dst []byte, p *Peering) []byte {
	dst = le.AppendUint32(le.AppendUint32(appendPG(appendHead(dst, p.Kind, p.ID), &p.PG), p.Disk), p.Decided)
	if p.Kind == KindPeerReply || p.Kind == KindPersist {
		dst = le.AppendUint64(dst, p.Run)
	}
	dst = le.AppendUint32(dst, p.Page)
	if p.Kind == KindPeer || p.Kind == KindPeerReply {
		dst = p.After.AppendTo(dst)
	}
	if p.Kind == KindPeerReply {
		dst = le.AppendUint64(dst, p.Answer)
	}
	dst = le.AppendUint32(append(dst, peeringFlags(p)), uint32(len(p.Chunks)))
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

// DecodePeering decodes a peering frame into p, reusing its slices: a request carries only the page it asks for, a reply no missing list, a list to persist nothing but it, its images and its run, and an acknowledgment only the interval it persisted or the part it asks for.
func DecodePeering(b []byte, data int, p *Peering) error {
	r, err := open(b, data, KindPeer, KindPeerReply, KindPersist, KindPersistAck)
	p.Kind, p.ID = r.kind, r.id
	p.PG = r.pg()
	p.Disk, p.Decided, p.Run = r.u32(), r.u32(), 0
	if p.Kind == KindPeerReply || p.Kind == KindPersist {
		p.Run = r.u64()
		r.bad = r.bad || p.Run == 0
	}
	p.Page, p.After, p.Answer = r.u32(), core.ChunkID{}, 0
	if p.Kind == KindPeer || p.Kind == KindPeerReply {
		p.After = r.chunk()
	}
	if p.Kind == KindPeerReply {
		p.Answer = r.u64()
	}
	f := r.u8()
	p.Lost, p.Last, p.More, p.Stood = f&peeringLost != 0, f&peeringLast != 0, f&peeringMore != 0, stood(f>>peeringStood)
	r.bad = r.bad || p.Stood > stoodLed || p.Last && p.Kind != KindPeerReply && p.Kind != KindPersist || p.More && (p.Kind != KindPersistAck || p.Decided != 0)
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
	if p.Disk == 0 || p.Kind != KindPeerReply && (len(p.Chunks) > 0 || p.Lost || p.Stood != 0) || p.Kind != KindPersist && len(p.Missing) > 0 ||
		p.Kind != KindPeerReply && p.Kind != KindPersist && len(p.Images) > 0 ||
		p.Decided != 0 && p.Kind != KindPeerReply && p.Kind != KindPersistAck {
		r.bad = true
	}
	return r.done(err)
}
