//go:build unix

package storetest

import (
	"fmt"
	"syscall"
	"testing"
)

// UnreachableAddress returns "127.0.0.1:<port>" of a TCP port that refuses
// every connection until the test ends. The test holds the port bound
// without listening on it: a connection gets a reset, and no other
// process can listen on the port meanwhile. (A port that a test releases
// and only then dials may be taken by another server in between, which
// then answers.)
func UnreachableAddress(t testing.TB) string {
	t.Helper()
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, syscall.IPPROTO_TCP)
	if err != nil {
		t.Fatalf("socket: %v", err)
	}
	syscall.CloseOnExec(fd)
	t.Cleanup(func() { _ = syscall.Close(fd) })
	if err := syscall.Bind(fd, &syscall.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}); err != nil {
		t.Fatalf("bind: %v", err)
	}
	sa, err := syscall.Getsockname(fd)
	if err != nil {
		t.Fatalf("getsockname: %v", err)
	}
	addr, ok := sa.(*syscall.SockaddrInet4)
	if !ok || addr.Port == 0 {
		t.Fatalf("getsockname: %v", sa)
	}
	return fmt.Sprintf("127.0.0.1:%d", addr.Port)
}
