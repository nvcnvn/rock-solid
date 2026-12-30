package fsclient

// The plants of this file break a mount for the runs of other packages, each set before its first session.

// PlantCarriesOnce plants a release that commits once, however long that takes: it frees the lock's key without what
// another process of the node let go of meanwhile.
func (g *Mount) PlantCarriesOnce() { g.plant.carriesOnce = true }

// PlantNoCut plants a truncate that leaves no purge entry, so that a later extension shows the bytes it cut.
func (g *Mount) PlantNoCut() { g.plant.noCut = true }

// PlantExtendOverPurge plants writes and truncates past a cut that wait for no purge of it.
func (g *Mount) PlantExtendOverPurge() { g.plant.extendOverPurge = true }

// PlantLockKeepsSize plants a lock's grant that leaves the daemon the size it held before.
func (g *Mount) PlantLockKeepsSize() { g.plant.lockKeepsSize = true }

// PlantSizeOwn plants a commit of the node's own end as the size, below another node's committed one.
func (g *Mount) PlantSizeOwn() { g.plant.sizeOwn = true }
