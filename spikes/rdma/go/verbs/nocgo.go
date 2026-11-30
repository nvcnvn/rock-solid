//go:build !cgo

package verbs

// HaveCgo reports that PollCgo is built in.
const HaveCgo = false

// PollCgo is Poll here, as the build has no cgo.
func (c *CQ) PollCgo(wcs uintptr, n int) int { return c.Poll(wcs, n) }
