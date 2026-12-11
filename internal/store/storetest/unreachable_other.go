//go:build !unix

package storetest

import (
	"net"
	"testing"
)

// UnreachableAddress returns "127.0.0.1:<port>" of a TCP port that nothing
// listened on a moment ago. Unlike on Unix, the port is not held: another
// process may listen on it before the test dials it.
func UnreachableAddress(t testing.TB) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}
