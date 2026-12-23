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
}
