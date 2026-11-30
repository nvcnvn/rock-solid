//go:build !cgo

package cgopoll

// Have reports that Poll goes through cgo.
const Have = false

// Poll is unavailable without cgo.
func Poll(f, cq uintptr, n int, wcs uintptr) int { panic("cgopoll: built without cgo") }
