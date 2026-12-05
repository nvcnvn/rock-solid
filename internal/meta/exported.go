package meta

import (
	"encoding/binary"
	"errors"
	"fmt"
)

// ExportRecord is the newest metadata export the control plane committed: when it was taken, in
// Unix seconds, whether it passed verification, when the newest verified one was taken, 0 for
// none, and Every, the seconds within which its exporter runs the next.
type ExportRecord struct {
	At, LastVerified, Every uint64
	Verified                bool
}

// ErrExportBehind refuses an export's verdict taken before the recorded one, or at the same
// second with a different verdict.
var ErrExportBehind = errors.New("meta: the control plane records a newer export")

func exportRecordKey() []byte { return ctlKey(CtlExport, nil) }

// An export record: At, LastVerified and Every as uvarints, then 1 if it verified, else 0.
func appendExport(dst []byte, r *ExportRecord) []byte {
	v := byte(0)
	if r.Verified {
		v = 1
	}
	return append(binary.AppendUvarint(binary.AppendUvarint(binary.AppendUvarint(dst, r.At), r.LastVerified), r.Every), v)
}

func decodeExport(v []byte) (ExportRecord, error) {
	d := decoder{b: v}
	r := ExportRecord{At: d.uvarint(), LastVerified: d.uvarint(), Every: d.uvarint()}
	f := d.byte()
	r.Verified = f == 1
	if d.bad || len(d.b) != 0 || f > 1 || r.At == 0 || r.LastVerified > r.At || r.Verified && r.LastVerified != r.At {
		return ExportRecord{}, ErrMalformed
	}
	return r, nil
}

// Export is the committed record of the newest metadata export, At 0 for none.
func (c *Control) Export() ExportRecord { return c.export }

// Exported stages export e's outcome for the next Txn: its time in Unix seconds, its verdict and
// Every. The verdict the record already holds changes nothing, so a retry is answered alike;
// ErrExportBehind for one taken earlier, which would hide the newer verdict, or at the same second
// with the other verdict, since neither can say which export it was.
func (c *Control) Exported(e ExportRecord) error {
	last := c.export
	if c.stagedExport != nil {
		last = *c.stagedExport
	}
	switch {
	case e.At == last.At && e.Verified == last.Verified:
		return nil
	case e.At <= last.At:
		return fmt.Errorf("%w: it was taken at %d, this one at %d", ErrExportBehind, last.At, e.At)
	}
	r := ExportRecord{At: e.At, Verified: e.Verified, LastVerified: last.LastVerified, Every: e.Every}
	if e.Verified {
		r.LastVerified = e.At
	}
	c.stagedExport = &r
	return nil
}

// exportOps appends the write of the staged export record to a Txn giving n.
func (c *Control) exportOps(ops []Op, n *ctlState) []Op {
	if c.stagedExport == nil {
		return ops
	}
	n.export = *c.stagedExport
	return append(ops, Put(exportRecordKey(), appendExport(nil, &n.export)))
}
