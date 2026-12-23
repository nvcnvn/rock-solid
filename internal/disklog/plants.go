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
	// NoRoom has the log find no segment free, as on a full disk: a fault, not a bug (SetNoRoom).
	NoRoom bool
}

// SetNoRoom turns Plants.NoRoom on or off, for a run whose disk is full for a while.
func (l *Log) SetNoRoom(on bool) { l.cfg.Plants.NoRoom = on }

func (l *Log) freeMap() []uint64 {
	if l.cfg.Plants.NoRoom {
		return nil
	}
	return l.free
}

// ReviewPieces is, for the review's runs, the live run pieces, Block left 0, that no loadable manifest is made of and that are not dying.
func (l *Log) ReviewPieces() []BlobRef {
	other := map[BlobRef]bool{}
	note := func(ref BlobRef) { ref.Block = 0; other[ref] = true }
	for _, c := range l.live {
		for _, e := range c.entries {
			for _, ref := range e.pieces {
				note(ref)
			}
		}
	}
	for _, d := range l.dying {
		note(d.ref)
	}
	var out []BlobRef
	for i := range l.pieces.recs {
		r := &l.pieces.recs[i]
		for _, sp := range r.spans {
			if ref := (BlobRef{Segment: r.segment, LSN: r.lsn, Entry: sp.entry}); !other[ref] {
				out = append(out, ref)
			}
		}
	}
	return out
}
