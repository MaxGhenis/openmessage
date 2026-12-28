package localapi

import (
	"context"
	"net"
	"testing"
)

// A dial to a port nobody listens on must read as refused on every platform.
// Windows reports it as WSAECONNREFUSED, which syscall.ECONNREFUSED misses,
// so the app looked "unreachable" there instead of "not running".
func TestIsConnectionRefusedOnARealRefusedDial(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	listener.Close()

	client := NewClient("http://"+address, "")
	_, _, err = client.Status(context.Background())
	if err == nil {
		t.Fatal("Status() against a closed port succeeded")
	}
	if !IsConnectionRefused(err) {
		t.Fatalf("IsConnectionRefused(%v) = false, want true", err)
	}
	if IsConnectionRefused(context.DeadlineExceeded) {
		t.Fatal("a timeout must not read as refused")
	}
}
