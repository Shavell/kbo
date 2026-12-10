package gateway

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// serveTLS serves h over TLS until the test ends.
//
// At the end it waits for every request the test sent to be answered,
// but not for the server's connections to close: net/http lingers 500 ms
// (rstAvoidanceDelay) before it closes a connection whose request body
// the handler did not read to the end, such as a refused PUT, and
// httptest.Server.Close waits for that. The linger only protects the
// answer on a real network; the server closes in the background instead.
func serveTLS(t *testing.T, h http.Handler) *httptest.Server {
	t.Helper()
	var requests inflight
	ts := httptest.NewTLSServer(requests.track(h))
	t.Cleanup(func() {
		go ts.Close()
		if !requests.wait(10 * time.Second) {
			t.Error("a request was still being served 10 s after the test ended")
		}
	})
	return ts
}

// inflight counts the requests a handler is serving.
type inflight struct {
	mu     sync.Mutex
	closed bool
	wg     sync.WaitGroup
}

func (f *inflight) track(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		if f.closed {
			f.mu.Unlock()
			panic(http.ErrAbortHandler) // the test is over
		}
		f.wg.Add(1)
		f.mu.Unlock()
		defer f.wg.Done()
		h.ServeHTTP(w, r)
	})
}

// wait refuses new requests and waits until the ones being served are
// answered, at most for timeout. It reports whether they were.
func (f *inflight) wait(timeout time.Duration) bool {
	f.mu.Lock()
	f.closed = true
	f.mu.Unlock()
	done := make(chan struct{})
	go func() { f.wg.Wait(); close(done) }()
	select {
	case <-done:
		return true
	case <-time.After(timeout):
		return false
	}
}
