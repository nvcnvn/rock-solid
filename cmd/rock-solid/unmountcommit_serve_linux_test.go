package main

import (
	"net"
	"net/http"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/csi"
)

// serveMounter serves m at the Unix socket sock until the test ends.
func serveMounter(t *testing.T, sock string, m *csi.Mounter) {
	t.Helper()
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() { _ = http.Serve(l, m) }()
}
