//go:build cgo

// Package cgopoll calls poll_cq through a cgo trampoline, for comparing cgo with the verbs
// package's own trampoline; it is a package of its own since a cgo package may hold no assembly.
package cgopoll

/*
#include <stdint.h>
static int poll_via(uintptr_t f, uintptr_t cq, int n, uintptr_t wc) {
	return ((int (*)(void *, int, void *))f)((void *)cq, n, (void *)wc);
}
*/
import "C"

// Have reports that Poll goes through cgo.
const Have = true

// Poll calls poll_cq at f on cq for up to n completions into wcs.
func Poll(f, cq uintptr, n int, wcs uintptr) int {
	return int(C.poll_via(C.uintptr_t(f), C.uintptr_t(cq), C.int(n), C.uintptr_t(wcs)))
}
