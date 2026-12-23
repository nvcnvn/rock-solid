package node

import (
	"slices"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

const (
	// PurgePatience is how long a purger waits for the answer to a punch before it leaves the file's entry
	// for later. It doubles for a placement group each time, up to purgePatienceMax, so one that is only slow
	// is waited for in the end.
	PurgePatience    = core.Tick(1_000_000)
	purgePatienceMax = 32 * PurgePatience
	// purgeRest is how many times as long as a purger waited in vain for a placement group it sends that group
	// no punch, so a group that answers reads and no punch takes a fifth of its time at most.
	purgeRest = 4
	// purgeTurns bounds the entries one call has a purger leave, so a list of them does not stall the loop.
	purgeTurns = 64
)

// sentPunch is a punch a purger client has in flight, since at.
type sentPunch struct {
	token uint64
	pg    core.PGID
	file  chunkstore.File
	index uint32
	at    core.Tick
}

// silentPG is a placement group that did not answer a punch in time: patience is how long its next one is
// waited for. While silent, every punch to it is left at once: until rest, and while probing, as a read sent
// at since is not answered. A read probes it, as a punch left in flight would keep the client's oldest
// request behind punches given up later, whose late copies a primary then takes for new.
type silentPG struct {
	pg                    core.PGID
	patience, since, rest core.Tick
	silent, probing       bool
}

func chunkOf(p *meta.PurgePunch) core.ChunkID {
	return core.ChunkID{Volume: core.VolumeID(p.Volume), Inode: core.InodeID(p.Inode), Index: p.Index}
}

func (pc *purgeClient) silence(pg core.PGID) int {
	return slices.IndexFunc(pc.silent, func(s silentPG) bool { return s.pg == pg })
}

func (pc *purgeClient) isSilent(pg core.PGID) bool {
	i := pc.silence(pg)
	return i >= 0 && pc.silent[i].silent
}

// leaveLate gives up the punches of pc not answered in time, has the purger leave their entries, and probes
// their placement groups; and has it try the entries it left again once a group that was silent answers.
func (d *Device) leaveLate(ctx *core.Context, pc *purgeClient, out *DeviceOutput) {
	ph := &d.ph
	for i := 0; i < len(pc.sent) && !ph.plants.waitsAlways; {
		p := pc.sent[i]
		j, patience := pc.silence(p.pg), PurgePatience
		if j >= 0 {
			patience = pc.silent[j].patience
			if pc.silent[j].silent {
				patience = 0
			}
		}
		if ctx.Now-p.at < patience {
			i++
			continue
		}
		pc.sent = slices.Delete(pc.sent, i, i+1)
		if !ph.plants.keepLeft {
			pc.cl.DropPunch(p.token)
		}
		d.sv.PunchLeft(p.token, false)
		if patience == 0 {
			continue
		}
		if j < 0 {
			j = len(pc.silent)
			pc.silent = append(pc.silent, silentPG{pg: p.pg})
		}
		s := &pc.silent[j]
		*s = silentPG{pg: p.pg, patience: min(2*patience, purgePatienceMax), since: ctx.Now, rest: ctx.Now + purgeRest*patience, silent: true}
		if ph.plants.samePatience {
			s.patience = patience
		}
		ph.out.Reset()
		s.probing = pc.cl.Read(ctx, probeToken(p.pg), p.file, uint64(p.index)*core.ChunkSize, core.BlockSize, &ph.out) == nil
		d.purgeOut(ctx, pc, out)
	}
	for i := range pc.silent {
		if s := &pc.silent[i]; s.silent && !s.probing && ctx.Now >= s.rest {
			s.silent = false
			d.sv.PurgeAgain(pc.group)
		}
	}
}

// probeToken names pg's probe, apart from every punch, whose token has meta.ServerToken set.
func probeToken(pg core.PGID) uint64 { return uint64(pg.Pool)<<32 | uint64(pg.Index) }

// probed takes the answer to a probe, whatever it says: its placement group serves. One silent for longer than
// any patience was down, not slow, so its next punch is waited for no longer than the last.
func (pc *purgeClient) probed(now core.Tick, token uint64) {
	for i := range pc.silent {
		if s := &pc.silent[i]; probeToken(s.pg) == token && s.probing {
			s.probing = false
			if now-s.since > purgePatienceMax {
				s.patience = max(s.patience/2, PurgePatience)
			}
		}
	}
}

// newTable ends the rest of every silent group: a new table may name it another primary.
func (pc *purgeClient) newTable() {
	for i := range pc.silent {
		pc.silent[i].rest = 0
	}
}
