package gateway

import (
	"bytes"
	"context"
	"crypto/rand"
	"io"
	"math"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/Shavell/kbo/internal/limit"
)

// smallSendBuffers gives the gateway's connections a small send buffer,
// so that a slow reader holds up the gateway's writes instead of the
// kernel taking in most of the object.
type smallSendBuffers struct{ net.Listener }

func (l smallSendBuffers) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if tc, ok := c.(*net.TCPConn); ok {
		_ = tc.SetWriteBuffer(16 << 10)
	}
	return c, err
}

// served returns how long the gateway served the request with method on
// path, from its log. The line is written once the handler returned,
// which may be after the client got its answer.
func (gw *testGateway) served(t *testing.T, method, path string) time.Duration {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		for _, line := range gw.log.lines() {
			if line.Message == "request" && line.Attrs["method"] == method && line.Attrs["path"] == path {
				d, err := time.ParseDuration(line.Attrs["duration"])
				if err != nil {
					t.Fatal(err)
				}
				return d
			}
		}
	}
	t.Fatalf("the gateway logged no %s %s", method, path)
	return 0
}

func randomBytes(t *testing.T, n int) []byte {
	t.Helper()
	data := make([]byte, n)
	if _, err := rand.Read(data); err != nil {
		t.Fatal(err)
	}
	return data
}

// A transfer that its client throttles lasts several times the gateway's
// idle timeout, and the gateway never finds it idle: the client sends or
// reads a piece several times a second (internal/limit), and the gateway
// moves its deadline whenever a piece arrives or before it writes the
// next writePiece bytes. The gateway here has an idle timeout of half a
// second, and a throttled transfer takes about four times that. The
// rate is so low that a client would need longer than the idle timeout
// to take in copyBufferSize bytes, the most the gateway reads from its
// storage at once.
func TestThrottledTransfersOutlastTheIdleTimeout(t *testing.T) {
	const (
		rate        = 384 << 10 // pieces of 48 KiB, one every 125 ms
		size        = 768 << 10 // about 1.9 s at the rate
		idleTimeout = 500 * time.Millisecond
	)
	if copyBufferSize*time.Second/rate <= idleTimeout {
		t.Fatal("the rate is too high to show that the gateway writes in pieces")
	}
	gw := startGatewayOn(t, func(s *Server) {
		s.IdleTimeout = idleTimeout
		s.idleEvery = 20 * time.Millisecond
	}, func(l net.Listener) net.Listener { return smallSendBuffers{l} })
	// throttled returns a client with a limiter of its own.
	throttled := func(t *testing.T) *Client {
		client, err := NewClient(gw.url, adminToken, gw.ca, WithLimit(limit.New(rate)))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(client.Close)
		return client
	}
	data := randomBytes(t, size)
	gw.put(t, "throttled/down", string(data))

	t.Run("an upload", func(t *testing.T) {
		t.Parallel()
		if _, err := throttled(t).Put(t.Context(), "throttled/up", bytes.NewReader(data)); err != nil {
			t.Fatal(err)
		}
		if got := gw.served(t, http.MethodPut, "/v1/objects/throttled/up"); got < 2*idleTimeout {
			t.Fatalf("the upload took %v: not long enough to test the idle timeout of %v", got, idleTimeout)
		}
		if got := gw.get(t, "throttled/up"); got.Body != string(data) {
			t.Fatalf("stored %d bytes, want the %d sent", len(got.Body), len(data))
		}
	})

	t.Run("a download", func(t *testing.T) {
		t.Parallel()
		rc, _, err := throttled(t).Get(t.Context(), "throttled/down")
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(rc)
		rc.Close()
		if err != nil || !bytes.Equal(got, data) {
			t.Fatalf("read %d bytes, err %v; want the %d stored", len(got), err, len(data))
		}
		if took := gw.served(t, http.MethodGet, "/v1/objects/throttled/down"); took < 2*idleTimeout {
			t.Fatalf("the gateway wrote the download in %v: not long enough to test the idle timeout of %v", took, idleTimeout)
		}
	})
}

// limitClock is a limiter's clock that never sleeps: a sleep moves it to
// the sleep's end, unless another one already moved it further.
type limitClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *limitClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *limitClock) SleepUntil(ctx context.Context, end time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if end.After(c.now) {
		c.now = end
	}
	return ctx.Err()
}

// The gateway's own limit (spec.gateway.bandwidth) bounds every upload
// and download together, whoever sends them.
func TestTheGatewayLimitBoundsAllTransfers(t *testing.T) {
	const rate, transfers, size = 1 << 20, 4, 2 << 20
	clock := &limitClock{now: testNow}
	l := limit.NewWithClock(rate, clock)
	gw := startGateway(t, func(s *Server) { s.Limit = l })
	client, err := NewClient(gw.url, adminToken, gw.ca)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	data := randomBytes(t, size)
	key := func(i int) string { return "limited/" + string(rune('a'+i)) }

	// concurrently runs one transfer per key and returns how long they
	// took together on the limiter's clock.
	concurrently := func(transfer func(key string) error) time.Duration {
		t.Helper()
		start := clock.Now()
		errs := make(chan error, transfers)
		for i := range transfers {
			go func() { errs <- transfer(key(i)) }()
		}
		for range transfers {
			if err := <-errs; err != nil {
				t.Fatal(err)
			}
		}
		return clock.Now().Sub(start)
	}
	within := func(what string, got, want time.Duration) {
		t.Helper()
		if math.Abs(float64(got-want)) > 0.005*float64(want) {
			t.Errorf("%s took %v at %d B/s, want %v", what, got, rate, want)
		}
	}

	uploads := concurrently(func(key string) error {
		_, err := client.Put(t.Context(), key, bytes.NewReader(data))
		return err
	})
	// The bucket starts full: one piece passes at once.
	within("4 uploads of 2 MiB", uploads, time.Duration(float64(transfers*size-l.Piece())/rate*float64(time.Second)))

	downloads := concurrently(func(key string) error {
		rc, _, err := client.Get(t.Context(), key)
		if err != nil {
			return err
		}
		defer rc.Close()
		got, err := io.ReadAll(rc)
		if err == nil && !bytes.Equal(got, data) {
			t.Errorf("%s: read %d bytes, want the %d stored", key, len(got), len(data))
		}
		return err
	})
	within("4 downloads of 2 MiB", downloads, time.Duration(float64(transfers*size)/rate*float64(time.Second)))
}
