// Package limit bounds the rate of data transfers with a token bucket of
// bytes. An agent shares one Limiter among all its transfers through the
// storage gateway, in both directions, and a gateway one among all object
// bodies it receives and sends (docs/design.md §4, §5.1).
//
// A transfer moves at most a piece at a time and lets each piece pass only
// when the bucket holds it: a piece takes about an eighth of a second at
// the limit (at least 1 KiB, at most 256 KiB), so a throttled transfer
// still makes progress several times a second, far more often than the
// gateway's idle timeout requires.
package limit

import (
	"context"
	"io"
	"math"
	"sync"
	"time"
)

const (
	// MinPiece is the smallest piece: the most a transfer moves at once,
	// and the size of the bucket.
	MinPiece = 1 << 10
	// MaxPiece is the largest piece.
	MaxPiece = 256 << 10
	// piecesPerSecond sets a piece to this fraction of a second's worth of
	// bytes, within MinPiece and MaxPiece.
	piecesPerSecond = 8
)

// Clock is the time a Limiter goes by.
type Clock interface {
	Now() time.Time
	// SleepUntil waits until t or until ctx ends, whichever comes first,
	// and then returns ctx's error.
	SleepUntil(ctx context.Context, t time.Time) error
}

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

func (realClock) SleepUntil(ctx context.Context, t time.Time) error {
	d := time.Until(t)
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// Limiter lets bytes pass at a rate. It is safe for concurrent use, and
// transfers that share it share the rate: each waits for its pieces in the
// order it asked for them. A nil *Limiter does not limit.
type Limiter struct {
	rate  float64 // bytes per second
	piece int
	clock Clock

	mu sync.Mutex
	// tokens are the bytes that may pass now; negative while transfers
	// wait for bytes they took ahead of time.
	tokens float64
	last   time.Time
}

// New returns a Limiter that lets bytesPerSecond pass, or nil, which does
// not limit, when bytesPerSecond is not positive.
func New(bytesPerSecond int64) *Limiter { return NewWithClock(bytesPerSecond, realClock{}) }

// NewWithClock is New with another clock, for tests.
func NewWithClock(bytesPerSecond int64, clock Clock) *Limiter {
	if bytesPerSecond <= 0 {
		return nil
	}
	piece := PieceFor(bytesPerSecond)
	return &Limiter{rate: float64(bytesPerSecond), piece: piece, clock: clock, tokens: float64(piece), last: clock.Now()}
}

// PieceFor returns the piece of a limit of bytesPerSecond.
func PieceFor(bytesPerSecond int64) int {
	return int(min(max(bytesPerSecond/piecesPerSecond, MinPiece), MaxPiece))
}

// Rate returns the limit in bytes per second; 0 for nil.
func (l *Limiter) Rate() int64 {
	if l == nil {
		return 0
	}
	return int64(l.rate)
}

// Piece returns the most a transfer moves at once; MaxInt for nil.
func (l *Limiter) Piece() int {
	if l == nil {
		return math.MaxInt
	}
	return l.piece
}

// Wait takes n bytes from the bucket and returns when they may pass, or
// with ctx's error when ctx ends first. Bytes are taken ahead of time: a
// transfer that asks while others wait queues behind them.
func (l *Limiter) Wait(ctx context.Context, n int) error {
	if l == nil || n <= 0 {
		return nil
	}
	l.mu.Lock()
	now := l.clock.Now()
	if elapsed := now.Sub(l.last); elapsed > 0 {
		l.tokens = min(l.tokens+elapsed.Seconds()*l.rate, float64(l.piece))
		l.last = now
	}
	l.tokens -= float64(n)
	var wait time.Duration
	if l.tokens < 0 {
		wait = time.Duration(math.Ceil(-l.tokens / l.rate * float64(time.Second)))
	}
	l.mu.Unlock()
	if wait <= 0 {
		return ctx.Err()
	}
	return l.clock.SleepUntil(ctx, now.Add(wait))
}

// Reader returns a reader of r that reads at most a piece at a time and
// returns each piece when it may pass. Its reads fail with ctx's error
// once ctx ends. For nil it returns r.
func (l *Limiter) Reader(ctx context.Context, r io.Reader) io.Reader {
	if l == nil {
		return r
	}
	return &reader{ctx: ctx, r: r, l: l}
}

// ReadCloser is Reader for a stream that must be closed, such as the body
// of a response.
func (l *Limiter) ReadCloser(ctx context.Context, rc io.ReadCloser) io.ReadCloser {
	if l == nil {
		return rc
	}
	return readCloser{Reader: l.Reader(ctx, rc), Closer: rc}
}

type reader struct {
	ctx context.Context
	r   io.Reader
	l   *Limiter
}

func (r *reader) Read(p []byte) (int, error) {
	if len(p) > r.l.piece {
		p = p[:r.l.piece]
	}
	n, err := r.r.Read(p)
	if n > 0 {
		if werr := r.l.Wait(r.ctx, n); werr != nil {
			return n, werr
		}
	}
	return n, err
}

type readCloser struct {
	io.Reader
	io.Closer
}
