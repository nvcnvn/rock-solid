//go:build !linux

package tcp

// liveness sets nothing off Linux, where the driver only runs in tests.
func liveness(int) error { return nil }
