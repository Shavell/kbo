package controller

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"k8s.io/client-go/rest"
)

// A failed exec request must not carry the command (it is in the URL's
// query) into the error, which goes to the status and an Event.
func TestRemoteExecutorErrorHidesCommand(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet { // refuse the WebSocket upgrade: fall back to SPDY
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Error("no hijacker")
			return
		}
		c, _, err := hj.Hijack()
		if err == nil {
			_ = c.Close()
		}
	}))
	defer srv.Close()
	e, err := NewRemoteExecutor(&rest.Config{Host: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.Exec(context.Background(), "ns", "p", "c", []string{"/bin/sh", "-c", "echo s3cr3t-value"}, io.Discard)
	if err == nil {
		t.Fatal("exec against a closing server succeeded")
	}
	if strings.Contains(err.Error(), "s3cr3t") || strings.Contains(err.Error(), "command=") {
		t.Fatalf("error carries the command: %v", err)
	}
}
