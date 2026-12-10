package gateway

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/Shavell/kbo/internal/store"
	"github.com/Shavell/kbo/internal/store/fs"
)

func TestReadinessAt(t *testing.T) {
	checked := time.Date(2027, 1, 15, 8, 0, 0, 0, time.UTC)
	ready := Readiness{Ready: true, Checked: checked}
	for _, tc := range []struct {
		name string
		r    Readiness
		now  time.Time
		want Readiness
	}{
		{"a good probe just now", ready, checked, ready},
		{"a good probe exactly three intervals ago", ready, checked.Add(3 * time.Minute), ready},
		{
			"a good probe just over three intervals ago", ready, checked.Add(3*time.Minute + time.Nanosecond),
			Readiness{Checked: checked, Message: "the storage was not probed since 2027-01-15T08:00:00Z"},
		},
		{"a good probe in the future", ready, checked.Add(-time.Hour), ready},
		{
			"a failed probe long ago", Readiness{Message: "write: storage unavailable", Checked: checked}, checked.Add(time.Hour),
			Readiness{Message: "write: storage unavailable", Checked: checked},
		},
		{
			"a good probe of a read-only gateway long ago", Readiness{Ready: true, Checked: checked, ReadOnly: true}, checked.Add(time.Hour),
			Readiness{Checked: checked, ReadOnly: true, Message: "the storage was not probed since 2027-01-15T08:00:00Z"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantEqual(t, "readinessAt", readinessAt(tc.r, tc.now, time.Minute), tc.want)
		})
	}
}

// probing is a Server on a file store, with a clock at testNow and the
// fakes it was built with.
type probing struct {
	server  *Server
	storage *storeSpy
	clock   *fakeClock
	log     *logRecorder
}

func setupProbing(t *testing.T, readOnly bool) probing {
	t.Helper()
	back, err := fs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { back.Close() })
	p := probing{storage: &storeSpy{Store: back}, clock: &fakeClock{now: testNow}, log: &logRecorder{}}
	p.server = &Server{
		Store: p.storage, Key: testKey, ReadOnly: readOnly, ProbeInterval: time.Minute,
		Log: slog.New(p.log), now: p.clock.Now,
	}
	return p
}

// down is the error of a storage that is down.
var down = &wrapped{msg: "dial tcp: connection refused", err: store.ErrUnavailable}

func TestServerProbe(t *testing.T) {
	t.Run("a storage that works", func(t *testing.T) {
		p := setupProbing(t, false)

		got := p.server.Probe(t.Context())

		wantEqual(t, "readiness", got, Readiness{Ready: true, Checked: testNow.UTC()})
		wantEqual(t, "changes", p.storage.changed(), []string{"Put kbo-probe/<nonce>", "Delete kbo-probe/<nonce>", "Delete kbo-probe/<nonce>"})
		wantEqual(t, "log", p.log.lines(), []logLine{{Level: slog.LevelInfo, Message: "storage probe succeeded"}})
	})

	t.Run("a storage that is down", func(t *testing.T) {
		p := setupProbing(t, false)
		p.storage.fail(down)

		got := p.server.Probe(t.Context())

		wantEqual(t, "readiness", got, Readiness{Message: "write: dial tcp: connection refused", Checked: testNow.UTC()})
		wantEqual(t, "log", p.log.lines(), []logLine{{
			Level: slog.LevelWarn, Message: "storage probe failed", Attrs: map[string]string{"error": "write: dial tcp: connection refused"},
		}})
	})

	t.Run("a read-only gateway", func(t *testing.T) {
		p := setupProbing(t, true)

		got := p.server.Probe(t.Context())

		wantEqual(t, "readiness", got, Readiness{Ready: true, Checked: testNow.UTC(), ReadOnly: true})
		wantEqual(t, "changes", p.storage.changed(), []string(nil))
	})

	t.Run("the same result twice", func(t *testing.T) {
		p := setupProbing(t, false)
		p.server.Probe(t.Context())
		p.clock.set(testNow.Add(time.Minute))

		got := p.server.Probe(t.Context())

		wantEqual(t, "readiness", got, Readiness{Ready: true, Checked: testNow.Add(time.Minute).UTC()})
		wantEqual(t, "log", p.log.lines(), []logLine{{Level: slog.LevelInfo, Message: "storage probe succeeded"}})
	})

	t.Run("a failure after a good probe", func(t *testing.T) {
		p := setupProbing(t, false)
		p.server.Probe(t.Context())
		p.storage.fail(down)

		got := p.server.Probe(t.Context())

		wantEqual(t, "readiness", got, Readiness{Message: "write: dial tcp: connection refused", Checked: testNow.UTC()})
		wantEqual(t, "log", p.log.lines(), []logLine{
			{Level: slog.LevelInfo, Message: "storage probe succeeded"},
			{Level: slog.LevelWarn, Message: "storage probe failed", Attrs: map[string]string{"error": "write: dial tcp: connection refused"}},
		})
	})
}

func TestServerStatus(t *testing.T) {
	t.Run("never probed", func(t *testing.T) {
		p := setupProbing(t, false)

		wantEqual(t, "status", p.server.Status(), Readiness{Message: "the storage was not probed yet"})
	})

	t.Run("never probed, read-only", func(t *testing.T) {
		p := setupProbing(t, true)

		wantEqual(t, "status", p.server.Status(), Readiness{Message: "the storage was not probed yet", ReadOnly: true})
	})

	t.Run("a good probe three intervals ago", func(t *testing.T) {
		p := setupProbing(t, false)
		p.server.Probe(t.Context())
		p.clock.set(testNow.Add(3 * time.Minute))

		wantEqual(t, "status", p.server.Status(), Readiness{Ready: true, Checked: testNow.UTC()})
	})

	t.Run("a good probe more than three intervals ago", func(t *testing.T) {
		p := setupProbing(t, false)
		p.server.Probe(t.Context())
		p.clock.set(testNow.Add(3*time.Minute + time.Second))

		wantEqual(t, "status", p.server.Status(), Readiness{
			Checked: testNow.UTC(), Message: "the storage was not probed since 2027-01-15T08:00:00Z",
		})
	})
}

func TestServerRunProbes(t *testing.T) {
	t.Run("a context that has ended: one probe, which fails", func(t *testing.T) {
		p := setupProbing(t, false)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		p.server.RunProbes(ctx)

		wantEqual(t, "status", p.server.Status(), Readiness{Message: "write: context canceled", Checked: testNow.UTC()})
		wantEqual(t, "changes", p.storage.changed(), []string{"Put kbo-probe/<nonce>"})
	})

	t.Run("a probe every interval until the context ends", func(t *testing.T) {
		p := setupProbing(t, false)
		p.server.ProbeInterval = time.Millisecond
		probes := make(chan struct{}, 1)
		p.server.Store = &probeCounter{Store: p.server.Store, probes: probes}
		ctx, cancel := context.WithCancel(t.Context())
		stopped := make(chan struct{})
		go func() { p.server.RunProbes(ctx); close(stopped) }()

		for range 3 {
			select {
			case <-probes:
			case <-time.After(10 * time.Second):
				t.Fatal("no probe")
			}
		}
		cancel()
		select {
		case <-stopped:
		case <-time.After(10 * time.Second):
			t.Fatal("RunProbes did not stop when its context ended")
		}
	})
}

// probeCounter signals each probe's write, unless a signal is pending.
type probeCounter struct {
	store.Store
	probes chan struct{}
}

func (s *probeCounter) Put(ctx context.Context, key string, r io.Reader) (store.Object, error) {
	select {
	case s.probes <- struct{}{}:
	default:
	}
	return s.Store.Put(ctx, key, r)
}
