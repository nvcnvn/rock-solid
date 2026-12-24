package meta

import "errors"

// ErrSettled reports a settle of a file whose allocation ends at its size, which has nothing to purge.
var ErrSettled = errors.New("meta: no chunk past the size")

// Settle has the bytes of inode's allocation past its size purged, but for those below the highest
// mark of a mount that has it open: a purge entry that Settles, put while none is pending and the
// attributes are still a, whose ctime it moves so that every node that reads them next sees them
// changed and reads the entry before it extends the file. It is ErrSettled when a holds no chunk
// past the size, as after a truncate that cut the ones the caller looked at: every entry names space.
func (f *FS) Settle(inode uint64, a *Attr, now int64) error {
	e := a.Allocated(a.Size)
	if e.empty() && !f.settlesEmpty {
		return ErrSettled
	}
	b := *a
	b.Ctime = Ctime(a, now)
	if err := f.Extend(inode, a, &b); err != nil {
		return err
	}
	e.Settles = true
	k := f.slotKey(slotOf(inode), SlotPurge, inode)
	start := len(f.buf)
	f.buf = AppendPurge(f.buf, e)
	f.op(Put(k, f.val(start)))
	return f.end()
}
