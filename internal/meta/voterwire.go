package meta

import (
	"encoding/binary"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// A control-plane voter with no log asks every peer before it makes one (KindVoterAsk, the new
// log's ID and the round of asking), and each answers (KindVoterAnswer) whether it holds a log,
// the voters it recorded acting on a message of, the members of the newest configuration it
// applied, the round it answers, and the voters its applied state holds fenced and deleted.
const (
	KindVoterAsk    byte = 0x59
	KindVoterAnswer byte = 0x5a
)

// voterAnswer is a voter's answer to an ask of round: whether it holds a log, the nodes it heard
// (acted on a message of), the nodes of the newest configuration it applied, at index, and the
// voters its applied state holds fenced and deleted.
type voterAnswer struct {
	logged  bool
	heard   []uint32
	index   uint64
	members []uint32
	round   uint64
	voterSets
}

func encodeVoterAsk(pool core.BufPool, group, log, round uint64, msg *core.Msg) error {
	return encodeBody(pool, group, KindVoterAsk, 0, binary.AppendUvarint(binary.AppendUvarint(nil, log), round), msg)
}

// decodeVoterAsk is the log ID and round an ask names; one that does not decode, or names log 0,
// is ErrMalformed.
func decodeVoterAsk(pool core.BufPool, msg *core.Msg) (log, round uint64, err error) {
	b, err := untokened(pool, KindVoterAsk, msg)
	if err != nil {
		return 0, 0, err
	}
	d := decoder{b: b}
	log, round = d.uvarint(), d.uvarint()
	if d.bad || len(d.b) != 0 || log == 0 {
		return 0, 0, ErrMalformed
	}
	return log, round, nil
}

func encodeVoterAnswer(pool core.BufPool, group uint64, a *voterAnswer, msg *core.Msg) error {
	return encodeAnswer(pool, group, KindVoterAnswer, a, msg)
}

func encodeAnswer(pool core.BufPool, group uint64, kind byte, a *voterAnswer, msg *core.Msg) error {
	body := []byte{0}
	if a.logged {
		body[0] = 1
	}
	body = binary.AppendUvarint(appendNodes(body, a.heard), a.index)
	body = binary.AppendUvarint(appendNodes(body, a.members), a.round)
	return encodeBody(pool, group, kind, 0, appendNodes(appendNodes(body, a.fenced), a.deleted), msg)
}

func appendNodes(b []byte, nodes []uint32) []byte {
	b = binary.AppendUvarint(b, uint64(len(nodes)))
	for _, n := range nodes {
		b = binary.AppendUvarint(b, uint64(n))
	}
	return b
}

// decodeVoterAnswer decodes an answer into a, reusing its slices; one that does not decode is
// ErrMalformed.
func decodeVoterAnswer(pool core.BufPool, msg *core.Msg, a *voterAnswer) error {
	return decodeAnswer(pool, KindVoterAnswer, msg, a)
}

func decodeAnswer(pool core.BufPool, kind byte, msg *core.Msg, a *voterAnswer) error {
	b, err := untokened(pool, kind, msg)
	if err != nil {
		return err
	}
	d := decoder{b: b}
	logged := d.byte()
	a.logged = logged == 1
	a.heard = d.nodes(a.heard[:0])
	a.index = d.uvarint()
	a.members = d.nodes(a.members[:0])
	a.round = d.uvarint()
	a.fenced = d.nodes(a.fenced[:0])
	a.deleted = d.nodes(a.deleted[:0])
	if d.bad || len(d.b) != 0 || logged > 1 {
		return ErrMalformed
	}
	return nil
}

func (d *decoder) nodes(dst []uint32) []uint32 {
	n := d.uvarint()
	if n > uint64(len(d.b)) {
		d.bad = true
		return dst
	}
	for range n {
		v := d.uvarint()
		if v > 0xffffffff {
			d.bad = true
		}
		dst = append(dst, uint32(v))
	}
	return dst
}
