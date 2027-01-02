package fuseproto

import (
	"errors"
	"fmt"
)

// The kernel's side of the protocol, which the simulated kernel speaks: requests encoded, replies
// and notifications decoded.

// ErrReply is the error of a reply or notification whose length disagrees with its frame or layout.
var ErrReply = errors.New("fuseproto: reply does not match its layout")

// OutHeader is fuse_out_header: Error is 0 or a negated errno in a reply, the notification's code
// in a notification, whose Unique is 0.
type OutHeader struct {
	Error  int32
	Unique uint64
}

// Notification codes, an OutHeader's Error when its Unique is 0.
const (
	NotifyInvalInode = notifyInvalInode
	NotifyInvalEntry = notifyInvalEntry
	NotifyStore      = notifyStore
	NotifyResend     = notifyResend
)

// AppendRequest appends r as the kernel sends it, for the opcodes a simulated kernel or setup
// sends: INIT, its length following FUSE_INIT_EXT, LOOKUP, UNLINK, LINK, SYMLINK, GETXATTR, SETXATTR, CREATE, GETATTR,
// OPEN, READ, WRITE, FLUSH, RELEASE, FSYNC, the locks, INTERRUPT and both COPY_FILE_RANGEs.
func AppendRequest(dst []byte, r *Request) []byte {
	start := len(dst)
	dst = le.AppendUint32(dst, 0)
	dst = le.AppendUint32(dst, uint32(r.Opcode))
	dst = le.AppendUint64(dst, r.Unique)
	dst = le.AppendUint64(dst, r.NodeID)
	dst = le.AppendUint32(dst, r.UID)
	dst = le.AppendUint32(dst, r.GID)
	dst = le.AppendUint32(dst, r.PID)
	dst = le.AppendUint32(dst, 0)
	switch r.Opcode {
	case OpInit:
		dst = le.AppendUint32(dst, r.Init.Major)
		dst = le.AppendUint32(dst, r.Init.Minor)
		dst = le.AppendUint32(dst, r.Init.MaxReadahead)
		dst = le.AppendUint32(dst, uint32(r.Init.Flags))
		if r.Init.Flags&FlagInitExt != 0 {
			dst = le.AppendUint32(dst, uint32(r.Init.Flags>>32))
			dst = append(dst, make([]byte, 44)...)
		}
	case OpLookup, OpUnlink:
		dst = append(append(dst, r.Name...), 0)
	case OpCreate:
		dst = le.AppendUint32(dst, r.Flags)
		dst = le.AppendUint32(dst, r.Mode)
		dst = le.AppendUint32(dst, r.Umask)
		dst = le.AppendUint32(dst, r.OpFlags)
		dst = append(append(dst, r.Name...), 0)
	case OpMknod:
		dst = le.AppendUint32(dst, r.Mode)
		dst = le.AppendUint32(dst, r.Rdev)
		dst = le.AppendUint32(dst, r.Umask)
		dst = le.AppendUint32(dst, 0)
		dst = append(append(dst, r.Name...), 0)
	case OpLink:
		dst = le.AppendUint64(dst, r.OldNodeID)
		dst = append(append(dst, r.Name...), 0)
	case OpSymlink:
		dst = append(append(dst, r.Name...), 0)
		dst = append(append(dst, r.NewName...), 0)
	case OpGetxattr:
		dst = le.AppendUint64(dst, uint64(r.Size))
		dst = append(append(dst, r.Name...), 0)
	case OpSetxattr:
		dst = le.AppendUint32(dst, r.Size)
		dst = le.AppendUint32(dst, r.OpFlags)
		dst = append(append(dst, r.Name...), 0)
		dst = append(dst, r.Data...)
	case OpMkdir:
		dst = le.AppendUint32(dst, r.Mode)
		dst = le.AppendUint32(dst, r.Umask)
		dst = append(append(dst, r.Name...), 0)
	case OpRename:
		dst = le.AppendUint64(dst, r.NewDir)
		dst = append(append(dst, r.Name...), 0)
		dst = append(append(dst, r.NewName...), 0)
	case OpGetattr:
		dst = le.AppendUint64(dst, uint64(r.OpFlags))
		dst = le.AppendUint64(dst, r.Fh)
	case OpStatx:
		dst = le.AppendUint64(dst, uint64(r.OpFlags))
		dst = le.AppendUint64(dst, r.Fh)
		dst = le.AppendUint32(dst, r.StatxFlags)
		dst = le.AppendUint32(dst, r.StatxMask)
	case OpOpen:
		dst = le.AppendUint32(dst, r.Flags)
		dst = le.AppendUint32(dst, r.OpFlags)
	case OpSetattr:
		s := &r.Setattr
		dst = le.AppendUint64(dst, uint64(s.Valid))
		for _, v := range [...]uint64{s.Fh, s.Size, s.LockOwner, s.Atime, s.Mtime, s.Ctime} {
			dst = le.AppendUint64(dst, v)
		}
		for _, v := range [...]uint32{s.AtimeNsec, s.MtimeNsec, s.CtimeNsec, s.Mode, 0, s.UID, s.GID, 0} {
			dst = le.AppendUint32(dst, v)
		}
	case OpRead, OpWrite:
		dst = le.AppendUint64(dst, r.Fh)
		dst = le.AppendUint64(dst, r.Offset)
		dst = le.AppendUint32(dst, r.Size)
		dst = le.AppendUint32(dst, r.OpFlags)
		dst = le.AppendUint64(dst, r.LockOwner)
		dst = le.AppendUint64(dst, uint64(r.Flags))
		dst = append(dst, r.Data...)
	case OpFlush:
		dst = le.AppendUint64(dst, r.Fh)
		dst = le.AppendUint64(dst, 0)
		dst = le.AppendUint64(dst, r.LockOwner)
	case OpRelease:
		dst = le.AppendUint64(dst, r.Fh)
		dst = le.AppendUint32(dst, r.Flags)
		dst = le.AppendUint32(dst, r.OpFlags)
		dst = le.AppendUint64(dst, r.LockOwner)
	case OpFsync:
		dst = le.AppendUint64(dst, r.Fh)
		dst = le.AppendUint64(dst, uint64(r.OpFlags))
	case OpGetlk, OpSetlk, OpSetlkw:
		dst = le.AppendUint64(dst, r.Fh)
		dst = le.AppendUint64(dst, r.LockOwner)
		dst = le.AppendUint64(dst, r.Lock.Start)
		dst = le.AppendUint64(dst, r.Lock.End)
		dst = le.AppendUint32(dst, r.Lock.Type)
		dst = le.AppendUint32(dst, r.Lock.PID)
		dst = le.AppendUint32(dst, r.OpFlags)
		dst = le.AppendUint32(dst, 0)
	case OpInterrupt:
		dst = le.AppendUint64(dst, r.Interrupted)
	case OpCopyFileRange, OpCopyFileRange64:
		for _, v := range [...]uint64{r.Fh, r.Offset, r.OutNodeID, r.OutFh, r.OutOffset, r.Length, 0} {
			dst = le.AppendUint64(dst, v)
		}
	case OpFallocate:
		for _, v := range [...]uint64{r.Fh, r.Offset, r.Length, uint64(r.OpFlags)} {
			dst = le.AppendUint64(dst, v)
		}
	default:
		panic(fmt.Sprintf("fuseproto: no request encoder for opcode %d", r.Opcode))
	}
	le.PutUint32(dst[start:], uint32(len(dst)-start))
	return dst
}

// DecodeReply splits a frame the daemon writes into its header and body.
func DecodeReply(frame []byte) (OutHeader, []byte, error) {
	if len(frame) < OutHeaderSize || uint64(le.Uint32(frame)) != uint64(len(frame)) {
		return OutHeader{}, nil, ErrReply
	}
	return OutHeader{Error: int32(le.Uint32(frame[4:])), Unique: le.Uint64(frame[8:])}, frame[OutHeaderSize:], nil
}

// DecodeEntry decodes the body of a LOOKUP reply.
func DecodeEntry(b []byte) (Entry, error) {
	if len(b) != entrySize {
		return Entry{}, ErrReply
	}
	return decodeEntry(b), nil
}

// DecodeAttrOut decodes the body of a GETATTR reply: how long the attributes may be cached, and
// the attributes.
func DecodeAttrOut(b []byte) (valid uint64, validNsec uint32, a Attr, err error) {
	if len(b) != 16+attrSize {
		return 0, 0, Attr{}, ErrReply
	}
	return le.Uint64(b), le.Uint32(b[8:]), decodeAttr(b[16:]), nil
}

// DecodeStatxOut decodes the body of a STATX reply as the kernel takes it: the attributes when
// its mask holds StatxBasic, the rdev from its major and minor, and the birth time, nil when the
// mask lacks StatxBtime.
func DecodeStatxOut(b []byte) (valid uint64, validNsec uint32, a Attr, birth *Time, err error) {
	if len(b) != statxOutSize || le.Uint32(b[32:])&StatxBasic != StatxBasic {
		return 0, 0, Attr{}, nil, ErrReply
	}
	x := b[32:]
	a = Attr{Blksize: le.Uint32(x[4:]), Nlink: le.Uint32(x[16:]), UID: le.Uint32(x[20:]), GID: le.Uint32(x[24:]),
		Mode: uint32(le.Uint16(x[28:])), Ino: le.Uint64(x[32:]), Size: le.Uint64(x[40:]), Blocks: le.Uint64(x[48:]),
		Atime: le.Uint64(x[64:]), AtimeNsec: le.Uint32(x[72:]), Ctime: le.Uint64(x[96:]), CtimeNsec: le.Uint32(x[104:]),
		Mtime: le.Uint64(x[112:]), MtimeNsec: le.Uint32(x[120:])}
	major, minor := le.Uint32(x[128:]), le.Uint32(x[132:])
	a.Rdev = minor&0xff | major<<8 | minor&^0xff<<12
	if le.Uint32(x)&StatxBtime != 0 {
		birth = &Time{Sec: le.Uint64(x[80:]), Nsec: le.Uint32(x[88:])}
	}
	return le.Uint64(b), le.Uint32(b[8:]), a, birth, nil
}

// DecodeOpen decodes the body of an OPEN reply.
func DecodeOpen(b []byte) (Open, error) {
	if len(b) != openSize {
		return Open{}, ErrReply
	}
	return Open{Fh: le.Uint64(b), Flags: le.Uint32(b[8:])}, nil
}

// DecodeWrite decodes the body of a WRITE reply, the bytes written.
func DecodeWrite(b []byte) (uint32, error) {
	if len(b) != 8 {
		return 0, ErrReply
	}
	return le.Uint32(b), nil
}

// DecodeInitOut decodes the body of an INIT reply.
func DecodeInitOut(b []byte) (InitOut, error) {
	if len(b) != initOutSize {
		return InitOut{}, ErrReply
	}
	return decodeInitOut(b), nil
}

// DecodeStore decodes the body of a store notification, its data aliasing b.
func DecodeStore(b []byte) (ino, off uint64, data []byte, err error) {
	if len(b) < 24 || uint64(len(b)-24) != le.Uint64(b[16:]) {
		return 0, 0, nil, ErrReply
	}
	return le.Uint64(b), le.Uint64(b[8:]), b[24:], nil
}

// DecodeInvalInode decodes the body of an inval_inode notification.
func DecodeInvalInode(b []byte) (ino uint64, off, length int64, err error) {
	if len(b) != 24 {
		return 0, 0, 0, ErrReply
	}
	return le.Uint64(b), int64(le.Uint64(b[8:])), int64(le.Uint64(b[16:])), nil
}

func decodeAttr(b []byte) Attr {
	return Attr{
		Ino: le.Uint64(b), Size: le.Uint64(b[8:]), Blocks: le.Uint64(b[16:]),
		Atime: le.Uint64(b[24:]), Mtime: le.Uint64(b[32:]), Ctime: le.Uint64(b[40:]),
		AtimeNsec: le.Uint32(b[48:]), MtimeNsec: le.Uint32(b[52:]), CtimeNsec: le.Uint32(b[56:]),
		Mode: le.Uint32(b[60:]), Nlink: le.Uint32(b[64:]), UID: le.Uint32(b[68:]), GID: le.Uint32(b[72:]),
		Rdev: le.Uint32(b[76:]), Blksize: le.Uint32(b[80:]), Flags: le.Uint32(b[84:]),
	}
}

func decodeEntry(b []byte) Entry {
	return Entry{
		NodeID: le.Uint64(b), Generation: le.Uint64(b[8:]), EntryValid: le.Uint64(b[16:]), AttrValid: le.Uint64(b[24:]),
		EntryValidNsec: le.Uint32(b[32:]), AttrValidNsec: le.Uint32(b[36:]), Attr: decodeAttr(b[40:]),
	}
}

func decodeInitOut(o []byte) InitOut {
	return InitOut{
		Major:               le.Uint32(o),
		Minor:               le.Uint32(o[4:]),
		MaxReadahead:        le.Uint32(o[8:]),
		Flags:               uint64(le.Uint32(o[12:])) | uint64(le.Uint32(o[32:]))<<32,
		MaxBackground:       le.Uint16(o[16:]),
		CongestionThreshold: le.Uint16(o[18:]),
		MaxWrite:            le.Uint32(o[20:]),
		TimeGran:            le.Uint32(o[24:]),
		MaxPages:            le.Uint16(o[28:]),
		MapAlignment:        le.Uint16(o[30:]),
		MaxStackDepth:       le.Uint32(o[36:]),
		RequestTimeout:      le.Uint16(o[40:]),
	}
}
