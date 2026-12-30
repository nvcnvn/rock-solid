package fuseproto

import "strconv"

var opNames = map[Opcode]string{
	OpLookup: "LOOKUP", OpForget: "FORGET", OpGetattr: "GETATTR", OpSetattr: "SETATTR", OpReadlink: "READLINK",
	OpSymlink: "SYMLINK", OpMknod: "MKNOD", OpMkdir: "MKDIR", OpUnlink: "UNLINK", OpRmdir: "RMDIR",
	OpRename: "RENAME", OpLink: "LINK", OpOpen: "OPEN", OpRead: "READ", OpWrite: "WRITE", OpStatfs: "STATFS",
	OpRelease: "RELEASE", OpFsync: "FSYNC", OpSetxattr: "SETXATTR", OpGetxattr: "GETXATTR",
	OpListxattr: "LISTXATTR", OpRemovexattr: "REMOVEXATTR", OpFlush: "FLUSH", OpInit: "INIT",
	OpOpendir: "OPENDIR", OpReleasedir: "RELEASEDIR", OpFsyncdir: "FSYNCDIR", OpAccess: "ACCESS",
	OpCreate: "CREATE", OpBatchForget: "BATCH_FORGET", OpReaddirplus: "READDIRPLUS", OpRename2: "RENAME2",
	OpTmpfile: "TMPFILE", OpStatx: "STATX", OpGetlk: "GETLK", OpSetlk: "SETLK", OpSetlkw: "SETLKW",
	OpInterrupt: "INTERRUPT", OpFallocate: "FALLOCATE", OpLseek: "LSEEK", OpCopyFileRange: "COPY_FILE_RANGE",
	OpCopyFileRange64: "COPY_FILE_RANGE_64",
}

// AppendName appends op's name, or its number for an opcode the codec does not decode.
func (op Opcode) AppendName(b []byte) []byte {
	if s, ok := opNames[op]; ok {
		return append(b, s...)
	}
	return strconv.AppendUint(b, uint64(op), 10)
}
