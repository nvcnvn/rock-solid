package chunkstore

import "github.com/nvcnvn/rock-solid/internal/core"

// AdmitView is write admission's token bucket as the store last refilled it, in blocks: whether
// chunk writes take tokens now and at what share of the rate, the cleaner's net freeing rate
// measured over the closed windows, the tokens left (below 0 in debt) and the net blocks, at most
// 0, those windows carry into the open one, the chunks whose next write it holds back, and the
// blocks the cleaner freed and those its copies, checkpoints and merges spent since the open
// window began at WindowAt.
type AdmitView struct {
	Charging     bool
	Measured     bool
	Share        float64
	PerSec       float64
	Tokens       float64
	Carry        float64
	Held         int
	Freed, Spent uint64
	WindowAt     core.Tick
}

// Admission is the store's write admission, read without refilling its bucket; false while it
// does not serve or before its bucket's first window began.
func (s *Store) Admission() (AdmitView, bool) {
	a := &s.adm
	if s.phase != serving || !a.started {
		return AdmitView{}, false
	}
	free := s.log.FreeOutsideReserve()
	share, slowed := admitScale(free, s.cfg.cleanFree())
	spent := s.log.BackgroundBlocks()
	if s.plant.copiesOnly {
		spent = s.cl.stats.Copied
	}
	return AdmitView{
		Charging: s.chargeable(slowed) && !s.plant.noAdmission,
		Measured: a.measured, Share: share, PerSec: a.rate * float64(admitWindow), Tokens: a.tokens, Carry: a.carry,
		Held:  len(a.held) - a.heldHead,
		Freed: uint64(s.cl.stats.Freed)*uint64(s.sb.SegmentBlocks) - a.freed, Spent: spent - a.spent,
		WindowAt: a.windowAt,
	}, true
}

// chargeable reports whether a slowed store's chunk writes take tokens: with a rate measured and
// the cleaner running a pass or about to start one.
func (s *Store) chargeable(slowed bool) bool {
	return slowed && s.adm.measured && (len(s.cl.passes) > 0 || !s.cleanerIdle())
}
