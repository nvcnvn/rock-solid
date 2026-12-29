package meta

import (
	"encoding/binary"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
)

// MaxAudit is how many audit entries the leader keeps under ctl/audit/, deleting the oldest in
// the Txn that adds one past it.
const MaxAudit = 1000

// maxAuditsPerTxn is the most staged entries one Txn writes, one bit each of commit.audits.
const maxAuditsPerTxn = 64

// auditWait is an audit entry staged for an operator's command, written in the Txn that gives the
// state the command asked for.
type auditWait struct {
	a     Admin
	want  chunkstore.Pool
	entry []byte
}

func auditKey(seq uint64) []byte { return ctlKey(CtlAudit, bigEndian.AppendUint64(nil, seq)) }

// An audit entry: the time the command line read as a uvarint, then the command, its arguments,
// the operator and the leader's note, each as length and bytes, the command and the operator cut
// to 128 bytes and the arguments so the entry fits MaxValue.
func appendAudit(dst []byte, au *AuditInfo, note string) []byte {
	dst = binary.AppendUvarint(dst, au.At)
	cmd, op, args := au.Command[:min(128, len(au.Command))], au.Operator[:min(128, len(au.Operator))], au.Args
	if over := len(dst) + 4*binary.MaxVarintLen16 + len(cmd) + len(args) + len(op) + len(note) - MaxValue; over > 0 {
		args = args[:max(0, len(args)-over)]
	}
	for _, s := range [...]string{cmd, args, op, note} {
		dst = appendBytes(dst, []byte(s))
	}
	return dst
}

// Audit stages the audit entry of command a, which the leader took, with note, such as the
// refusals a forced command overrode, for the Txn that gives the state a asks, want being the
// pool an AdminPool asks; a command whose state already holds changes nothing and gets no entry, unless it resets a flicker count.
func (c *Control) Audit(a *Admin, want chunkstore.Pool, note string) {
	if !a.reset && took(&c.ctlState, a, want) {
		return
	}
	c.audits = append(c.audits, auditWait{a: *a, want: want, entry: appendAudit(nil, &a.Audit, note)})
}

// auditOps appends to a Txn giving p's state the entry of each staged command that state takes,
// and the deletes that keep MaxAudit entries; the entries leave the stage once it commits.
func (c *Control) auditOps(ops []Op, p *commit) []Op {
	n := &p.next
	p.audits = 0
	for i, w := range c.audits[:min(maxAuditsPerTxn, len(c.audits))] {
		if !took(n, &w.a, w.want) || !w.a.reset && took(&c.ctlState, &w.a, w.want) {
			continue
		}
		p.audits |= 1 << i
		ops = append(ops, Put(auditKey(n.auditHi), w.entry))
		n.auditHi++
		if n.auditHi-n.auditLo > MaxAudit {
			ops = append(ops, Delete(auditKey(n.auditLo)))
			n.auditLo++
		}
	}
	return ops
}

// auditRoom bounds the bytes auditOps adds to a Txn: each entry it may write, its key and the
// delete of the oldest.
func (c *Control) auditRoom() int {
	n := 0
	for _, w := range c.audits[:min(maxAuditsPerTxn, len(c.audits))] {
		n += len(w.entry) + 64
	}
	return n
}

// unaudit drops the staged entry of command a, refused before it committed.
func (c *Control) unaudit(a *Admin) {
	if i := slices.IndexFunc(c.audits, func(w auditWait) bool { return sameAdmin(&w.a, a) }); i >= 0 {
		c.audits = slices.Delete(c.audits, i, i+1)
	}
}

// auditing reports whether the audit entry of command a is staged.
func (c *Control) auditing(a *Admin) bool {
	return slices.ContainsFunc(c.audits, func(w auditWait) bool { return sameAdmin(&w.a, a) })
}

func sameAdmin(a, b *Admin) bool {
	return a.Op == b.Op && a.Disk == b.Disk && a.Pool == b.Pool && a.PG == b.PG && a.Interval == b.Interval && a.Node == b.Node && a.End == b.End && slices.Equal(a.Disks, b.Disks) && a.Audit == b.Audit
}

func pgID(a *Admin) core.PGID { return core.PGID{Pool: a.Pool, Index: a.PG} }

// settleAudits drops the staged entries a committed p wrote.
func (c *Control) settleAudits(p *commit) {
	i := 0
	c.audits = slices.DeleteFunc(c.audits, func(w auditWait) bool {
		wrote := i < maxAuditsPerTxn && p.audits&(1<<i) != 0
		i++
		return wrote
	})
}

// leftFor reports whether a record's time left is a deadline d from now, rounded down to an
// AgeStep in a Txn made within an AgeStep after.
func leftFor(left, d core.Tick) bool { return left <= d && left+2*AgeStep >= d }

// took reports whether s holds what command a asks, want being the pool an AdminPool asks: a drain,
// its end with the disk in use, a disk gone, the pool, a give-up of the interval, the PG's pin and members, every disk
// of the node in maintenance or held as asked, to about the deadline asked, refilled, and the node's fact as asked.
func took(s *ctlState, a *Admin, want chunkstore.Pool) bool {
	disk := func(id uint32) *DiskEntry {
		if id == 0 || int(id) > len(s.disks) {
			return nil
		}
		return &s.disks[id-1]
	}
	node := func(f func(d *DiskEntry) bool) bool {
		return !slices.ContainsFunc(s.disks, func(d DiskEntry) bool { return d.Node == a.Node && !d.Gone && !f(&d) })
	}
	switch a.Op {
	case AdminDrain, AdminUndrain:
		d := disk(a.Disk)
		return d != nil && !d.Gone && d.Drain == (a.Op == AdminDrain) && !(a.Op == AdminUndrain && d.Out)
	case AdminLost, AdminRemove:
		d := disk(a.Disk)
		return d != nil && d.Gone
	case AdminPool:
		i, ok := slices.BinarySearchFunc(s.pools, a.Pool, cmpPool)
		return ok && s.pools[i].Pool == want
	case AdminGiveUp, AdminEdit:
		pg := pgID(a)
		e := s.table.Entry(pg)
		if e == nil {
			return false
		}
		if a.Op == AdminGiveUp {
			return slices.ContainsFunc(e.GiveUps, func(g chunkstore.GiveUp) bool { return g.Interval >= a.Interval })
		}
		ms, err := editMembers(e)
		return err == nil && e.Pinned == a.Pin && (len(a.Disks) == 0 || slices.Equal(ms, a.Disks))
	case AdminMaintenance:
		return node(func(d *DiskEntry) bool { return d.Maint != a.End && (a.End || leftFor(d.MaintLeft, a.For)) })
	case AdminHold:
		return node(func(d *DiskEntry) bool { return d.Hold != a.End && (a.End || leftFor(d.HoldLeft, a.For)) })
	case AdminRefill:
		return node(func(d *DiskEntry) bool { return d.Age >= chunkstore.RefillAfter })
	case AdminOutOfService:
		return slices.Contains(s.out, a.Node) != a.End
	case AdminFinalize:
		return s.format >= a.Level
	case AdminReplaceVoter:
		return len(s.smap.Groups) > 0 && slices.Contains(s.smap.Groups[0].Voters, a.Voter)
	case AdminVoterAddr:
		i, ok := slices.BinarySearchFunc(s.voterSets.addrs, a.Node, cmpAddr)
		return ok && s.voterSets.addrs[i].addr == a.Addr
	}
	return false
}

// AuditEntry is a committed audit entry: its sequence number, the time the command line read, in
// Unix seconds, the command, its arguments, the operator and the leader's note.
type AuditEntry struct {
	Seq, At                       uint64
	Command, Args, Operator, Note string
}

// AuditNext is the sequence number the next audit entry takes, 0 before the first.
func (c *Control) AuditNext() uint64 { return c.auditHi }

// AuditTail appends to dst the newest n committed audit entries of st, which c was loaded from or
// leads, oldest first; an entry that does not decode is skipped.
func (c *Control) AuditTail(st *State, n uint64, dst []AuditEntry) ([]AuditEntry, error) {
	var r ScanResult
	if err := st.Scan(auditKey(max(c.auditLo, c.auditHi-min(n, c.auditHi))), auditKey(c.auditHi), int(n)+1, &r); err != nil {
		return dst, err
	}
	for _, kv := range r.KVs {
		if len(kv.Key) != 10 {
			continue
		}
		d := decoder{b: kv.Value}
		e := AuditEntry{Seq: bigEndian.Uint64(kv.Key[2:]), At: d.uvarint()}
		e.Command, e.Args, e.Operator, e.Note = string(d.bytes()), string(d.bytes()), string(d.bytes()), string(d.bytes())
		if !d.bad {
			dst = append(dst, e)
		}
	}
	return dst, nil
}
