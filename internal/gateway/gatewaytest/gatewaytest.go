// Package gatewaytest runs a store behind a storage gateway that limits
// its bandwidth (spec.gateway.bandwidth), for the tests of the stores: the
// gateway hands a store the body of an upload a piece of its limiter at a
// time, at the limiter's rate, and reads a download from the store at that
// rate too, writing it to the client in pieces of at most 32 KiB. A store
// behind a limited gateway must take both in its stride.
package gatewaytest

import (
	"bytes"
	"context"
	"crypto/rand"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Shavell/kbo/internal/gateway"
	"github.com/Shavell/kbo/internal/limit"
	"github.com/Shavell/kbo/internal/store"
)

// MaxWrite is the most the gateway writes to a client at once.
const MaxWrite = 32 << 10

// Options tune CheckLimitedTransfers.
type Options struct {
	// Rate is the gateway's limit in bytes per second; 1 MiB/s when 0.
	Rate int64
	// Size of the object sent through the gateway and read back; 2.5 MiB
	// when 0, about 2.5 s each way at 1 MiB/s.
	Size int
}

// CheckLimitedTransfers serves back through a gateway with a bandwidth
// limit, uploads an object through it and downloads it again, and fails
// the test unless:
//   - the object comes back unchanged;
//   - each transfer took at least as long as the limit requires;
//   - the store read the upload in pieces of at most the limiter's piece;
//   - the gateway wrote the download in pieces of at most MaxWrite bytes.
//
// It returns how long the download took.
func CheckLimitedTransfers(t *testing.T, back store.Store, opts Options) time.Duration {
	t.Helper()
	if opts.Rate == 0 {
		opts.Rate = 1 << 20
	}
	if opts.Size == 0 {
		opts.Size = 5 << 19
	}
	limiter := limit.New(opts.Rate)
	spy := &uploadSpy{Store: back}
	key, err := gateway.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	server := &gateway.Server{Store: spy, Key: key, Limit: limiter}
	writes := &writeSpy{}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/objects/") {
			w = &recordingWriter{ResponseWriter: w, spy: writes}
		}
		server.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)
	token, err := gateway.Sign(key, gateway.Claims{Access: gateway.AccessAdmin, Expires: time.Now().Add(time.Hour).Unix(), Subject: "gatewaytest"})
	if err != nil {
		t.Fatal(err)
	}
	client, err := gateway.NewClient(ts.URL, token, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)

	data := make([]byte, opts.Size)
	if _, err := rand.Read(data); err != nil {
		t.Fatal(err)
	}
	// The bucket holds a piece at the start, and a piece more passes
	// before the first wait: the rest takes the limit's time.
	least := time.Duration(float64(opts.Size-2*limiter.Piece()) / float64(opts.Rate) * float64(time.Second) * 0.9)
	ctx, cancel := context.WithTimeout(context.Background(), 10*least+time.Minute)
	defer cancel()

	start := time.Now()
	obj, err := client.Put(ctx, "limited/object", bytes.NewReader(data))
	if err != nil {
		t.Fatalf("upload through the limited gateway: %v", err)
	}
	if took := time.Since(start); took < least {
		t.Errorf("the upload of %d bytes took %v at %d B/s, want at least %v", opts.Size, took, opts.Rate, least)
	}
	if obj.Size != int64(opts.Size) {
		t.Errorf("stored %d bytes, want %d", obj.Size, opts.Size)
	}
	if got := spy.largest(); got > limiter.Piece() || got == 0 {
		t.Errorf("the store read the upload in pieces of up to %d bytes, want at most %d", got, limiter.Piece())
	}

	start = time.Now()
	rc, _, err := client.Get(ctx, "limited/object")
	if err != nil {
		t.Fatalf("download through the limited gateway: %v", err)
	}
	got, err := io.ReadAll(rc)
	rc.Close()
	took := time.Since(start)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("downloaded %d bytes (%v), want the %d uploaded", len(got), err, len(data))
	}
	if took < least {
		t.Errorf("the download of %d bytes took %v at %d B/s, want at least %v", opts.Size, took, opts.Rate, least)
	}
	count, largest, total := writes.result()
	if largest > MaxWrite || total != opts.Size || count < opts.Size/MaxWrite {
		t.Errorf("the gateway wrote %d bytes in %d writes of up to %d bytes, want %d in writes of at most %d",
			total, count, largest, opts.Size, MaxWrite)
	}
	return took
}

// uploadSpy records the largest read a store makes on an upload's body.
type uploadSpy struct {
	store.Store
	mu  sync.Mutex
	max int
}

func (s *uploadSpy) Put(ctx context.Context, key string, r io.Reader) (store.Object, error) {
	return s.Store.Put(ctx, key, &spyReader{r: r, spy: s})
}

func (s *uploadSpy) largest() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.max
}

type spyReader struct {
	r   io.Reader
	spy *uploadSpy
}

func (r *spyReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	r.spy.mu.Lock()
	r.spy.max = max(r.spy.max, n)
	r.spy.mu.Unlock()
	return n, err
}

// writeSpy records the writes of downloads.
type writeSpy struct {
	mu                    sync.Mutex
	count, largest, total int
}

func (s *writeSpy) result() (count, largest, total int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.count, s.largest, s.total
}

// recordingWriter records the writes of a response; Unwrap lets the
// gateway reach the connection's deadlines through it.
type recordingWriter struct {
	http.ResponseWriter
	spy *writeSpy
}

func (w *recordingWriter) Write(p []byte) (int, error) {
	w.spy.mu.Lock()
	w.spy.count++
	w.spy.largest = max(w.spy.largest, len(p))
	w.spy.total += len(p)
	w.spy.mu.Unlock()
	return w.ResponseWriter.Write(p)
}

func (w *recordingWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
