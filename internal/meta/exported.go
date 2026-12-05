package meta

import "encoding/binary"

// ExportRecord is the newest metadata export the control plane committed: when it was taken, in
// Unix seconds, whether it passed verification, and when the newest verified one was taken, 0 for
// none.
type ExportRecord struct {
	At, LastVerified uint64
	Verified         bool
}

func exportRecordKey() []byte { return ctlKey(CtlExport, nil) }

// An export record: At and LastVerified as uvarints, then 1 if it verified, else 0.
func appendExport(dst []byte, r *ExportRecord) []byte {
	v := byte(0)
	if r.Verified {
		v = 1
	}
	return append(binary.AppendUvarint(binary.AppendUvarint(dst, r.At), r.LastVerified), v)
}

func decodeExport(v []byte) (ExportRecord, error) {
	d := decoder{b: v}
	r := ExportRecord{At: d.uvarint(), LastVerified: d.uvarint()}
	f := d.byte()
	r.Verified = f == 1
	if d.bad || len(d.b) != 0 || f > 1 || r.At == 0 || r.LastVerified > r.At || r.Verified && r.LastVerified != r.At {
		return ExportRecord{}, ErrMalformed
	}
	return r, nil
}

// Export is the committed record of the newest metadata export, At 0 for none.
func (c *Control) Export() ExportRecord { return c.export }

// Exported stages the outcome of an export taken at at, in Unix seconds, for the next Txn; one
// older than the newest committed or staged changes nothing.
func (c *Control) Exported(at uint64, verified bool) {
	last := c.export
	if c.stagedExport != nil {
		last = *c.stagedExport
	}
	if at == 0 || at <= last.At {
		return
	}
	r := ExportRecord{At: at, Verified: verified, LastVerified: last.LastVerified}
	if verified {
		r.LastVerified = at
	}
	c.stagedExport = &r
}

// exportOps appends the write of the staged export record to a Txn giving n.
func (c *Control) exportOps(ops []Op, n *ctlState) []Op {
	if c.stagedExport == nil {
		return ops
	}
	n.export = *c.stagedExport
	return append(ops, Put(exportRecordKey(), appendExport(nil, &n.export)))
}
