package sim

import (
	"encoding/binary"
	"maps"
	"slices"
	"strconv"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
)

// Dump appends node n's state as text lines: up, paused or down, its incarnation and boot clock,
// then each step pending at it in the order the run holds them: a message on its way to it, with
// what msg appends of its inline part when msg is not nil, a connection failure reaching it, a
// timer and a disk action.
func (n *Node) Dump(b []byte, msg func(b []byte, m *core.Msg) []byte) []byte {
	b = strconv.AppendUint(append(b, "node "...), uint64(n.id), 10)
	switch {
	case !n.up:
		b = strconv.AppendUint(append(b, " down until "...), uint64(n.until), 10)
	case n.paused:
		b = strconv.AppendUint(append(b, " paused until "...), uint64(n.until), 10)
	default:
		b = append(b, " up"...)
	}
	b = strconv.AppendUint(append(b, " gen "...), n.gen, 10)
	b = strconv.AppendUint(append(b, " boot "...), uint64(n.clock.Read(n.s.now).Boot), 10)
	b = append(b, '\n')
	for i := range n.s.items {
		it := &n.s.items[i]
		if it.node != n.id {
			continue
		}
		b = append(b, "  "...)
		switch it.kind {
		case ChooseDeliver:
			b = appendNodeID(append(b, "msg from "...), it.from)
			b = strconv.AppendUint(append(b, " to loop "...), uint64(it.loop), 10)
			b = strconv.AppendUint(append(b, " at "...), uint64(it.at), 10)
			if it.act.Reply {
				b = append(b, " reply"...)
			}
			b = strconv.AppendUint(append(b, " inline "...), uint64(it.act.Msg.Len), 10)
			if it.act.Msg.Buf != core.NoBuf {
				b = append(b, " +buf"...)
			}
			if msg != nil {
				b = msg(append(b, ' '), &it.act.Msg)
			}
		case ChoosePeerLost:
			b = appendNodeID(append(b, "conn lost from "...), it.from)
			b = strconv.AppendUint(append(b, " to loop "...), uint64(it.loop), 10)
			b = strconv.AppendUint(append(b, " at "...), uint64(it.at), 10)
		case ChooseTimer:
			b = strconv.AppendUint(append(b, "timer "...), uint64(it.act.Timer), 10)
			b = strconv.AppendUint(append(b, " loop "...), uint64(it.loop), 10)
			b = strconv.AppendUint(append(b, " at boot "...), uint64(it.act.At), 10)
			if it.stale {
				b = append(b, " stale"...)
			}
		case ChooseDisk:
			b = append(b, diskNames[it.act.Kind]...)
			b = strconv.AppendUint(append(b, " io "...), uint64(it.act.IO), 10)
			b = strconv.AppendUint(append(b, " lba "...), uint64(it.act.LBA), 10)
			b = strconv.AppendUint(append(b, " loop "...), uint64(it.loop), 10)
		}
		b = append(b, '\n')
	}
	return b
}

var diskNames = map[core.ActionKind]string{
	core.ActDiskRead: "disk read", core.ActDiskWrite: "disk write", core.ActDiskFsync: "disk fsync", core.ActDiskTrim: "disk trim",
}

func appendNodeID(b []byte, id core.NodeID) []byte {
	b = strconv.AppendUint(b, uint64(id.Node), 10)
	return strconv.AppendUint(append(b, '.'), uint64(id.Loop), 10)
}

// Dump appends the kernel's side of the mount as text lines: the requests it queued that the
// daemon has not read, those read and not answered, and the file handles whose close waits on
// their RELEASE's reply, each request as its opcode, unique and node ID.
func (m *Mount) Dump(b []byte) []byte {
	b = append(b, "  kernel queued"...)
	for _, f := range m.queue {
		b = appendFrame(b, f)
	}
	b = append(b, "\n  kernel processing"...)
	for _, s := range m.processing {
		b = appendFrame(b, s.frame)
	}
	b = append(b, "\n  kernel closing fh"...)
	for _, fh := range slices.Sorted(maps.Keys(m.closing)) {
		b = strconv.AppendUint(append(b, ' '), fh, 10)
	}
	return append(b, '\n')
}

func appendFrame(b []byte, f []byte) []byte {
	if len(f) < fuseproto.InHeaderSize {
		return append(b, " short"...)
	}
	b = fuseproto.Opcode(binary.LittleEndian.Uint32(f[4:])).AppendName(append(b, ' '))
	b = strconv.AppendUint(append(b, " 0x"...), binary.LittleEndian.Uint64(f[8:]), 16)
	return strconv.AppendUint(append(b, " node 0x"...), binary.LittleEndian.Uint64(f[16:]), 16)
}
