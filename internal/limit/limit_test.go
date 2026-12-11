package limit

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"sync"
	"testing"
	"time"
)

// fakeClock moves only when a transfer sleeps: a sleep advances it to the
// sleep's end, unless another one already took it further.
type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	sleeps []time.Duration
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Date(2027, 1, 15, 8, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) SleepUntil(ctx context.Context, end time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sleeps = append(c.sleeps, end.Sub(c.now))
	if end.After(c.now) {
		c.now = end
	}
	return ctx.Err()
}

// advance lets time pass without a transfer.
func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func (c *fakeClock) longestSleep() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	var longest time.Duration
	for _, d := range c.sleeps {
		longest = max(longest, d)
	}
	return longest
}

// zeros is an endless source that costs nothing to read.
type zeros struct{}

func (zeros) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

// copyThrough copies size bytes through the limiter and returns how long
// that took on the clock.
func copyThrough(t *testing.T, l *Limiter, c *fakeClock, size int64) time.Duration {
	t.Helper()
	start := c.Now()
	n, err := io.Copy(io.Discard, l.Reader(t.Context(), io.LimitReader(zeros{}, size)))
	if err != nil || n != size {
		t.Fatalf("copied %d bytes, err %v; want %d", n, err, size)
	}
	return c.Now().Sub(start)
}

func TestPieceFor(t *testing.T) {
	for _, tc := range []struct {
		rate int64
		want int
	}{
		{1, MinPiece},
		{8 << 10, MinPiece},
		{64 << 10, 8 << 10},
		{1 << 20, 128 << 10},
		{2 << 20, MaxPiece},
		{math.MaxInt64, MaxPiece},
	} {
		if got := PieceFor(tc.rate); got != tc.want {
			t.Errorf("PieceFor(%d) = %d, want %d", tc.rate, got, tc.want)
		}
	}
}

// A copy takes size/rate, less the full bucket it starts with, to within
// a tenth of a percent, at the smallest share an agent gets (64Ki split
// among 34 agents) up to a fast link.
func TestTheRateIsKept(t *testing.T) {
	for _, rate := range []int64{64 << 10 / 34, 64 << 10, 10 << 20, 1 << 30} {
		c := newFakeClock()
		l := NewWithClock(rate, c)
		size := min(20*rate, 64<<20) // 20 seconds at the limit, or 64 MiB
		got := copyThrough(t, l, c, size)

		want := time.Duration(float64(size-int64(l.Piece())) / float64(rate) * float64(time.Second))
		if diff := math.Abs(float64(got - want)); diff > 0.001*float64(want) {
			t.Errorf("%d B/s: %d bytes took %v, want %v", rate, size, got, want)
		}
	}
}

// A throttled transfer moves a piece at least every eighth of a second (a
// slower one every MinPiece bytes): far more often than any idle timeout
// of the gateway.
func TestAThrottledTransferMakesProgressOften(t *testing.T) {
	for _, tc := range []struct {
		rate int64
		gap  time.Duration
	}{
		{64 << 10 / 34, 532 * time.Millisecond}, // MinPiece at 1927 B/s
		{64 << 10, time.Second / 8},
		{50 << 20, 5 * time.Millisecond}, // MaxPiece at 50 MiB/s
	} {
		c := newFakeClock()
		l := NewWithClock(tc.rate, c)
		copyThrough(t, l, c, 2*tc.rate)
		if got := c.longestSleep(); got > tc.gap+time.Millisecond {
			t.Errorf("%d B/s: the longest wait for a piece was %v, want at most %v", tc.rate, got, tc.gap)
		}
	}
}

// Transfers that share a limiter share its rate: two of them together
// take as long as one that moves both.
func TestSharedTransfersShareTheRate(t *testing.T) {
	const rate = 1 << 20
	c := newFakeClock()
	l := NewWithClock(rate, c)
	a := l.Reader(t.Context(), io.LimitReader(zeros{}, 10*rate))
	b := l.Reader(t.Context(), io.LimitReader(zeros{}, 10*rate))
	buf := make([]byte, 64<<10)
	start := c.Now()
	var moved int64
	for done := 0; done < 2; {
		done = 0
		for _, r := range []io.Reader{a, b} {
			n, err := r.Read(buf)
			moved += int64(n)
			if err == io.EOF {
				done++
			} else if err != nil {
				t.Fatal(err)
			}
		}
	}
	got := c.Now().Sub(start)

	want := time.Duration(float64(moved-int64(l.Piece())) / rate * float64(time.Second))
	if moved != 20*rate || math.Abs(float64(got-want)) > 0.001*float64(want) {
		t.Fatalf("two transfers moved %d bytes in %v, want %d in %v", moved, got, 20*rate, want)
	}
}

// Concurrent transfers cannot together exceed the rate either.
func TestConcurrentTransfersShareTheRate(t *testing.T) {
	const rate, transfers, each = 4 << 20, 8, 8 << 20
	c := newFakeClock()
	l := NewWithClock(rate, c)
	start := c.Now()
	var wg sync.WaitGroup
	errs := make(chan error, transfers)
	for range transfers {
		wg.Go(func() {
			n, err := io.Copy(io.Discard, l.Reader(t.Context(), io.LimitReader(zeros{}, each)))
			if err == nil && n != each {
				err = errors.New("short copy")
			}
			errs <- err
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	got := c.Now().Sub(start)
	want := time.Duration(float64(transfers*each-l.Piece()) / rate * float64(time.Second))
	if math.Abs(float64(got-want)) > 0.001*float64(want) {
		t.Fatalf("%d concurrent transfers took %v, want %v", transfers, got, want)
	}
}

// Time without a transfer fills the bucket once, no more: after a pause
// one piece passes at once, the rest at the rate.
func TestAPauseAllowsOnePieceAtOnce(t *testing.T) {
	const rate = 1 << 20
	c := newFakeClock()
	l := NewWithClock(rate, c)
	copyThrough(t, l, c, rate)
	c.advance(time.Hour)

	got := copyThrough(t, l, c, int64(l.Piece()))
	if got != 0 {
		t.Fatalf("a piece after a pause waited %v, want no wait", got)
	}
	got = copyThrough(t, l, c, rate)
	if want := time.Second; got != want {
		t.Fatalf("a second's worth after the burst took %v, want %v", got, want)
	}
}

func TestReadsAreCutIntoPieces(t *testing.T) {
	c := newFakeClock()
	l := NewWithClock(64<<10, c)
	r := l.Reader(t.Context(), bytes.NewReader(make([]byte, 1<<20)))
	n, err := r.Read(make([]byte, 1<<20))
	if err != nil || n != l.Piece() {
		t.Fatalf("Read of 1 MiB returned %d bytes, err %v; want one piece of %d", n, err, l.Piece())
	}
}

func TestACancelledTransferStops(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	// The real clock: a cancelled transfer must not sleep for its piece.
	l := New(1 << 10)
	start := time.Now()
	r := l.Reader(ctx, io.LimitReader(zeros{}, 1<<20))
	_, err := io.Copy(io.Discard, r)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Fatalf("the cancelled transfer took %v", elapsed)
	}
}

// The real clock sleeps for the time a piece owes: a few milliseconds here.
func TestTheRealClockSleeps(t *testing.T) {
	l := New(64 << 20) // pieces of MaxPiece, 4 ms each
	start := time.Now()
	n, err := io.Copy(io.Discard, l.Reader(t.Context(), io.LimitReader(zeros{}, 3*MaxPiece)))
	if err != nil || n != 3*MaxPiece {
		t.Fatalf("copied %d bytes, err %v", n, err)
	}
	if elapsed := time.Since(start); elapsed < 7*time.Millisecond {
		t.Fatalf("three pieces at 64 MiB/s took %v, want at least 8 ms", elapsed)
	}
}

func TestNilDoesNotLimit(t *testing.T) {
	var l *Limiter
	src := bytes.NewReader([]byte("data"))
	if l.Reader(t.Context(), src) != io.Reader(src) {
		t.Fatal("nil wraps the reader")
	}
	if New(0) != nil || New(-1) != nil {
		t.Fatal("New of no rate is not nil")
	}
	if err := l.Wait(t.Context(), 1<<30); err != nil {
		t.Fatal(err)
	}
	if l.Rate() != 0 || l.Piece() != math.MaxInt {
		t.Fatalf("nil: rate %d, piece %d", l.Rate(), l.Piece())
	}
}
