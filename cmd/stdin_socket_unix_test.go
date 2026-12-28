//go:build !windows

package cmd

import (
	"os"
	"syscall"
	"testing"
)

// stdinSocket returns one end of a socket pair, the stdin Node gives a child.
func stdinSocket(t *testing.T) *os.File {
	t.Helper()
	pair, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	socket, peer := os.NewFile(uintptr(pair[0]), "socket"), os.NewFile(uintptr(pair[1]), "peer")
	t.Cleanup(func() {
		socket.Close()
		peer.Close()
	})
	return socket
}
