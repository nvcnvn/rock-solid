package fsclient

import "github.com/nvcnvn/rock-solid/internal/core"

// Kept is the memory a mount's write-back buffers lie in, which its holder keeps too, so that they
// outlive the daemon, and an index of what each file's writes still owe (docs/design/kept-buffers.md):
// a pool for the buffers and three calls. Each store of a call is made before the call returns,
// after every store of the calls before it.
type Kept interface {
	core.BufPool
	// Set makes e its file's entry, giving e its place in the index if it has none, and reports
	// false, storing nothing, when the index has no place left.
	Set(e *Entry) bool
	// Clear ends e's entry, if it has one, and takes back its place.
	Clear(e *Entry)
	// WriteState writes the mount's state as it is now, before any reply.
	WriteState()
}

// Entry is what a successor needs of the writes of file Ino no commit carried: the bytes [Base, Hi)
// that no flush stored, none if they are equal, in Buf of Size bytes, which starts at file offset At; the end
// of the writes, End, and the ctime of the file the furthest was made under; and how far past the
// kernel's offset the mount placed its last O_APPEND WRITE. Index is its place in the index, 0 for none.
type Entry struct {
	Index        uint32
	Size         uint32
	Ino          uint64
	Buf          core.IOBuf
	At, Base, Hi uint64
	End          uint64
	Ctime        int64
	Shift        uint64
}
