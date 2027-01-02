package fsclient

import "github.com/nvcnvn/rock-solid/internal/fuseproto"

type wait struct {
	o    *op
	slot int
	kind waitKind
}

// waitKind is the answer a wait is for, as a dump names it.
type waitKind uint8

const (
	waitRead waitKind = iota
	waitTxn
	waitChunk
	waitOpener
	waitDrop
)

var waitNames = [...]string{waitRead: "read", waitTxn: "txn", waitChunk: "chunk", waitOpener: "opener", waitDrop: "drop"}

// got is one read's answer: the first key's value, and every key and value for a scan.
type got struct {
	v  []byte
	ok bool
}

// The internal requests: a sum of the volume's usage, a read of its record or of an adopted file's size, inode and slot
// reservations, the word that a drain goes on, flushes of a full chunk nobody waits for, and drains, which no FUSE request names; opDrain
// stays the least, as the checks for a FUSE request compare with it.
const (
	opSum fuseproto.Opcode = 1<<32 - 1 - iota
	opVolume
	opSize
	opReserveInodes
	opReadFree
	opReserveSlots
	opStill
	// opLostName looks whether files that lost writes still have a name (lookFor).
	opLostName
	opBehind
	opDrain
)
