package fsclient

import (
	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
)

// version is the version of chunk i of ino: 0 while it does not exist, and 1 for bytes a test put in data.
func (h *mount) version(ino core.InodeID, i uint64) uint64 {
	if v := h.vers[core.ChunkID{Inode: ino, Index: uint32(i)}]; v != 0 {
		return v
	}
	if i*core.ChunkSize < uint64(len(h.data[uint64(ino)])) {
		return 1
	}
	return 0
}

func (h *mount) answerChunk(c ChunkCall) {
	if h.noRoom != nil && h.noRoom(c) {
		h.at()
		h.m.ChunkDone(&h.ctx, &chunkstore.Completion{Token: c.Token, Off: c.Off, Status: chunkstore.StatusNoSpace, Buf: core.NoBuf}, &h.out)
		return
	}
	b := h.data[uint64(c.File.Inode)]
	if v := h.version(c.File.Inode, c.Off/core.ChunkSize); c.At != 0 && c.At != v {
		h.m.ChunkDone(&h.ctx, &chunkstore.Completion{Token: c.Token, Off: c.Off, Len: uint32(c.Punch), Status: chunkstore.StatusMismatch, Version: v}, &h.out)
		return
	}
	for i := c.Off / core.ChunkSize; !c.Read && i*core.ChunkSize < c.Off+c.len(); i++ {
		if v := h.version(c.File.Inode, i); v != 0 || c.Punch == 0 {
			h.vers[core.ChunkID{Inode: c.File.Inode, Index: uint32(i)}] = max(v, 1) + 1
		}
	}
	if c.Punch != 0 {
		clear(b[min(c.Off, uint64(len(b))):min(c.Off+c.Punch, uint64(len(b)))])
	} else if !c.Read {
		if end := c.Off + uint64(len(c.Data)); end > uint64(len(b)) {
			b = append(b, make([]byte, end-uint64(len(b)))...)
		}
		copy(b[c.Off:], c.Data)
		h.data[uint64(c.File.Inode)] = b
	}
	h.at()
	end := c.Off + c.len()
	for off := c.Off; off < end; off = (off/core.ChunkSize + 1) * core.ChunkSize {
		n := min(end, (off/core.ChunkSize+1)*core.ChunkSize) - off
		done := chunkstore.Completion{Token: c.Token, Off: off, Len: uint32(n), Status: chunkstore.StatusOK}
		done.Version = h.version(c.File.Inode, off/core.ChunkSize)
		if c.Read {
			buf, err := h.ctx.Pool.AllocZeroed(int(off%core.BlockSize + n))
			if err != nil {
				h.t.Fatal(err)
			}
			if off < uint64(len(b)) {
				copy(h.ctx.Pool.Bytes(buf)[off%core.BlockSize:], b[off:min(uint64(len(b)), off+n)])
			}
			done.Buf = buf
		}
		h.m.ChunkDone(&h.ctx, &done, &h.out)
	}
}
