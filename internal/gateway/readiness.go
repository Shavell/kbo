package gateway

import (
	"context"
	"time"

	"github.com/Shavell/kbo/internal/store"
)

// RunProbes probes the storage now and then every ProbeInterval until ctx
// ends. /readyz and /v1/status report the result of the last probe.
func (s *Server) RunProbes(ctx context.Context) {
	s.init()
	ticker := time.NewTicker(s.ProbeInterval)
	defer ticker.Stop()
	for {
		s.Probe(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Probe probes the storage and records the result.
func (s *Server) Probe(ctx context.Context) Readiness {
	s.init()
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	err := store.Probe(ctx, s.Store, s.ReadOnly)
	r := Readiness{Ready: err == nil, Checked: s.now().UTC(), ReadOnly: s.ReadOnly}
	if err != nil {
		r.Message = err.Error()
	}
	s.mu.Lock()
	changed := s.readiness.Ready != r.Ready || s.readiness.Message != r.Message
	s.readiness = r
	s.mu.Unlock()
	if changed {
		if r.Ready {
			s.Log.Info("storage probe succeeded")
		} else {
			s.Log.Warn("storage probe failed", "error", r.Message)
		}
	}
	return r
}

// Status returns the result of the last probe. A result older than three
// probe intervals no longer counts as ready.
func (s *Server) Status() Readiness {
	s.init()
	s.mu.Lock()
	r := s.readiness
	s.mu.Unlock()
	return readinessAt(r, s.now(), s.ProbeInterval)
}

// readinessAt returns the result of a probe as it counts at now: a result
// older than three probe intervals no longer counts as ready.
func readinessAt(r Readiness, now time.Time, interval time.Duration) Readiness {
	if r.Ready && now.Sub(r.Checked) > 3*interval {
		r.Ready = false
		r.Message = "the storage was not probed since " + r.Checked.Format(time.RFC3339)
	}
	return r
}
