package disklog

// Plants are bugs a test of the log's owner plants to show that its invariants catch them.
type Plants struct {
	// PiecesDeadAtOnce drops dead run pieces before a segment header names the manifest that dropped them.
	PiecesDeadAtOnce bool
	// CleanableIgnoresReplay lets the cleaner take a segment holding records past the replay points.
	CleanableIgnoresReplay bool
	// FreedByNewest frees segments by the replay points of the newest durable manifest, though no segment header names it yet.
	FreedByNewest bool
	// LiveChainNewestOnly keeps of a manifest's chain only its newest entry among the live manifests.
	LiveChainNewestOnly bool
	// RecoveryForgetsNewest records every used segment's newest LSN as 0 at recovery.
	RecoveryForgetsNewest bool
	// DoubtInMemory has recovery erase a record it drops in doubt rather than mark it.
	DoubtInMemory bool
	// HeaderRotUnseen has recovery read a record header whose magic, version, length, place or LSN rotted as a torn round's.
	HeaderRotUnseen bool
	// DecisionDropped has recovery drop a decision record at the log's end whose header reads without a word.
	DecisionDropped bool
	// DecisionUnlisted has a decision's marker go out beside the round of its list, and recovery take it without that round.
	DecisionUnlisted bool
	// NoRoom has the log find no segment free, as on a full disk: a fault, not a bug (SetNoRoom).
	NoRoom bool
	// LostReturns has recovery leave a lost record's place as it is, so a later start that reads it well replays it.
	LostReturns bool
	// LSNsGivenAgain has a start write no record of its own, as releases before did: a round it did not see may come back, or pass for a later one.
	LSNsGivenAgain bool
}

// SetNoRoom turns Plants.NoRoom on or off, for a run whose disk is full for a while.
func (l *Log) SetNoRoom(on bool) { l.cfg.Plants.NoRoom = on }

func (l *Log) freeMap() []uint64 {
	if l.cfg.Plants.NoRoom {
		return nil
	}
	return l.free
}
