package fsclient

// The plants of this file break a mount for the runs of other packages, each set before its first session.

// PlantExtendOverPurge plants writes and truncates past a cut that wait for no purge of it.
func (g *Mount) PlantExtendOverPurge() { g.plant.extendOverPurge = true }

// PlantSizeOwn plants a commit of the node's own end as the size, below another node's committed one.
func (g *Mount) PlantSizeOwn() { g.plant.sizeOwn = true }
