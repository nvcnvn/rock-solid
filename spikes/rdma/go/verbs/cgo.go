//go:build cgo

package verbs

/*
#include <stdint.h>
static int poll_via(uintptr_t f, uintptr_t cq, int n, uintptr_t wc) {
	return ((int (*)(void *, int, void *))f)((void *)cq, n, (void *)wc);
}
*/
import "C"

// HaveCgo reports that PollCgo is built in.
const HaveCgo = true

// PollCgo is Poll through a cgo trampoline instead of purego, for comparing the two.
func (c *CQ) PollCgo(wcs uintptr, n int) int {
	return int(C.poll_via(C.uintptr_t(c.d.poll), C.uintptr_t(c.p), C.int(n), C.uintptr_t(wcs)))
}
