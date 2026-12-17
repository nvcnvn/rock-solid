package meta

import (
	"bytes"
	"encoding/binary"
	"math"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
)

// A pool's settings: replicas, min_live, data, parity, max_per_domain and pg_count as uvarints,
// overcommit and write_limit as bytes, failure_domain, locality and disk class as length and bytes, then, unless both are the
// defaults, flicker_limit as a byte and flicker_window as a uvarint.
func appendPool(dst []byte, p *chunkstore.Pool) []byte {
	for _, n := range [...]int{p.Replicas, p.MinLive, p.Data, p.Parity, p.MaxPerDomain, int(p.PGCount)} {
		dst = binary.AppendUvarint(dst, uint64(n))
	}
	over := byte(0)
	if p.Overcommit {
		over = 1
	}
	dst = append(dst, over, p.WriteLimit)
	for _, s := range [...]string{p.FailureDomain, p.Locality, p.DiskClass} {
		dst = appendBytes(dst, []byte(s))
	}
	if p.FlickerLimit != 0 || p.FlickerWindow != 0 {
		dst = binary.AppendUvarint(append(dst, p.FlickerLimit), uint64(p.FlickerWindow))
	}
	return dst
}

// decodePool decodes a pool's settings; ErrMalformed for any the pool rules refuse or appendPool would not write.
func decodePool(b []byte) (chunkstore.Pool, error) {
	d := decoder{b: b}
	var n [6]uint64
	for i := range n {
		if n[i] = d.uvarint(); n[i] > math.MaxInt32 {
			d.bad = true
		}
	}
	over, wl := d.byte(), d.byte()
	p := chunkstore.Pool{Replicas: int(n[0]), MinLive: int(n[1]), Data: int(n[2]), Parity: int(n[3]), MaxPerDomain: int(n[4]), PGCount: uint32(n[5]), Overcommit: over == 1, WriteLimit: wl}
	p.FailureDomain, p.Locality, p.DiskClass = string(d.bytes()), string(d.bytes()), string(d.bytes())
	if len(d.b) != 0 {
		p.FlickerLimit = d.byte()
		w := d.uvarint()
		d.bad = d.bad || w > math.MaxUint32
		p.FlickerWindow = uint32(w)
	}
	if d.bad || len(d.b) != 0 || p.Check() != nil || !bytes.Equal(appendPool(nil, &p), b) {
		return chunkstore.Pool{}, ErrMalformed
	}
	return p, nil
}
