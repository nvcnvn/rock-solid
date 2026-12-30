package fuseproto

import (
	"encoding/binary"
	"errors"
	"testing"
)

// Every opcode the codec decodes has a name, as explain mount prints it.
func TestEveryDecodedOpcodeHasAName(t *testing.T) {
	frame, n := make([]byte, InHeaderSize), 0
	for op := Opcode(1); op < 200; op++ {
		binary.LittleEndian.PutUint32(frame, InHeaderSize)
		binary.LittleEndian.PutUint32(frame[4:], uint32(op))
		var r Request
		if err := Decode(frame, &r); errors.Is(err, ErrOpcode) {
			continue
		}
		if n++; op.AppendName(nil)[0] < 'A' {
			t.Errorf("opcode %d is decoded and has no name", op)
		}
	}
	if n < 40 {
		t.Errorf("the codec decodes %d opcodes", n)
	}
}
