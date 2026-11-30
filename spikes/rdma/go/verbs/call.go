package verbs

import "unsafe"

// args is one C call: fn(a0, a1, a2, a3), its result in r. Each hot-path caller owns one in
// off-heap memory, so a call allocates nothing; purego.SyscallN allocates once per call.
type args struct {
	fn, a0, a1, a2, a3, r uintptr
}

//go:linkname runtime_cgocall runtime.cgocall
func runtime_cgocall(fn uintptr, arg unsafe.Pointer) int32

var call4ABI0 uintptr // set in call_arm64.s

// call4 calls a.fn on the system stack through runtime.cgocall, as purego and cgo do, which
// tells the scheduler the thread is in C; purego's fakecgo sets the runtime up for it.
func call4(a *args, fn, a0, a1, a2, a3 uintptr) uintptr {
	a.fn, a.a0, a.a1, a.a2, a.a3 = fn, a0, a1, a2, a3
	runtime_cgocall(call4ABI0, unsafe.Pointer(a))
	return a.r
}
