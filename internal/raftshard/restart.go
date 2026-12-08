package raftshard

// Restarted has s, started again on old's storage in its place, keep the fortification old gave
// its leader, even of a term its storage never held: its node's grant backs that leader's lease
// while it runs, and only a node's restart waits it out.
func (s *Shard) Restarted(old *Shard) {
	if s.plant.restartForgetsSupport {
		return
	}
	s.support, s.lead, s.leadID, s.lapseAt = old.support, old.lead, old.leadID, old.lapseAt
}
