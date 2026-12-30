package node

import (
	"fmt"

	"github.com/nvcnvn/rock-solid/internal/sim"
)

var swarmCallNames = map[uint64]string{sim.FileOpen: "open", sim.FileRead: "read", sim.FileClose: "close", sim.FileLock: "lock", sim.FileAppend: "append", sim.FileWrite: "write", sim.FileFsync: "fsync",
	sim.FileCreate: "create", sim.FileUnlink: "unlink", sim.FileRename: "rename", sim.FileTruncate: "truncate", sim.FilePunch: "punch", sim.FileLink: "link"}

func swarmCall(op sim.Op) string {
	kind := op.Input[0] & 0xff
	s := swarmCallNames[kind]
	switch kind {
	case sim.FileOpen, sim.FileCreate, sim.FileUnlink:
		s += " " + sim.UnpackName(op.Input[2])
	case sim.FileRename, sim.FileLink:
		s += " " + sim.UnpackName(op.Input[2]) + " to " + sim.UnpackName(op.Input[3])
	default:
		s += fmt.Sprintf(" of inode %d %v", op.Input[0]>>8, op.Input[1:])
	}
	if !op.Done {
		return fmt.Sprintf("%s from %d, not returned", s, op.Invoke)
	}
	return fmt.Sprintf("%s from %d to %d, answered %v", s, op.Invoke, op.Complete, op.Output)
}
