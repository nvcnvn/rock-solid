//go:build !linux

package csi

import "errors"

// HostFS is NodeFS on the host's mount table, which only Linux has here.
type HostFS struct{}

var errLinux = errors.New("csi: mounts need Linux")

// HolderRelease is a Release that fails off Linux.
func HolderRelease(string) func(string) error { return func(string) error { return errLinux } }

// Mounted reports false: no mount is served off Linux.
func Mounted(string) bool { return false }

// Unmount fails off Linux.
func Unmount(string) error { return errLinux }

// Bind fails off Linux.
func (HostFS) Bind(string, string, bool) error { return errLinux }

// Unbind fails off Linux.
func (HostFS) Unbind(string) error { return errLinux }

// Group fails off Linux.
func (HostFS) Group(string, int) error { return errLinux }
