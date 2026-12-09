package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Shavell/kbo/internal/store"
)

// Defaults of a Server.
const (
	DefaultMaxUploads    = 16
	DefaultProbeInterval = time.Minute
	DefaultIdleTimeout   = 5 * time.Minute
	DefaultQueueTimeout  = 30 * time.Second
	probeTimeout         = 45 * time.Second
	copyBufferSize       = 256 << 10
)

var (
	errNoChecksum = errors.New("the request carries no " + TrailerSHA256 + " trailer")
	errChecksum   = errors.New("the body does not match the " + TrailerSHA256 + " trailer")
)

// Server serves the gateway protocol on top of a store.
type Server struct {
	// Store is the storage behind the gateway.
	Store store.Store
	// Key verifies the tokens of requests.
	Key []byte
	// ReaderKey, when set, verifies tokens too, but only read tokens: it
	// is the key that readers outside the operator sign with.
	ReaderKey []byte
	// ReadOnly refuses every write and delete.
	ReadOnly bool
	// MaxUploads bounds the PUT requests served at the same time; each of
	// them may buffer a part of the object in memory.
	MaxUploads int
	// QueueTimeout is how long a PUT waits for a free upload slot before
	// it is refused as busy.
	QueueTimeout time.Duration
	// ProbeInterval is how often RunProbes probes the storage.
	ProbeInterval time.Duration
	// IdleTimeout aborts an upload or download that makes no progress.
	IdleTimeout time.Duration
	// Log receives one line per request.
	Log *slog.Logger

	once    sync.Once
	uploads chan struct{}

	mu        sync.Mutex
	readiness Readiness
}

func (s *Server) init() {
	s.once.Do(func() {
		if s.MaxUploads <= 0 {
			s.MaxUploads = DefaultMaxUploads
		}
		if s.QueueTimeout <= 0 {
			s.QueueTimeout = DefaultQueueTimeout
		}
		if s.ProbeInterval <= 0 {
			s.ProbeInterval = DefaultProbeInterval
		}
		if s.IdleTimeout <= 0 {
			s.IdleTimeout = DefaultIdleTimeout
		}
		if s.Log == nil {
			s.Log = slog.New(slog.DiscardHandler)
		}
		if s.ReadOnly {
			s.Store = store.ReadOnly(s.Store)
		}
		s.uploads = make(chan struct{}, s.MaxUploads)
		s.readiness = Readiness{Message: "the storage was not probed yet", ReadOnly: s.ReadOnly}
	})
}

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
	r := Readiness{Ready: err == nil, Checked: time.Now().UTC(), ReadOnly: s.ReadOnly}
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
	if r.Ready && time.Since(r.Checked) > 3*s.ProbeInterval {
		r.Ready = false
		r.Message = "the storage was not probed since " + r.Checked.Format(time.RFC3339)
	}
	return r
}

// ServeHTTP routes a request. Paths are matched by hand rather than with a
// ServeMux so that a key is validated exactly as it was sent, without the
// mux cleaning or redirecting it first.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.init()
	start := time.Now()
	rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
	subject := s.route(rec, r)
	if r.URL.Path == PathHealthz || r.URL.Path == PathReadyz {
		return
	}
	s.Log.Info("request",
		"method", r.Method, "path", r.URL.Path, "status", rec.status,
		"sent", rec.written, "subject", subject, "duration", time.Since(start).Round(time.Millisecond).String())
}

// route serves the request and returns the subject of its token, if any.
func (s *Server) route(w http.ResponseWriter, r *http.Request) string {
	p := r.URL.Path
	switch p {
	case PathHealthz:
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok\n")
		return ""
	case PathReadyz:
		// No details here: this endpoint needs no token.
		if s.Status().Ready {
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "ready\n")
		} else {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, "not ready\n")
		}
		return ""
	}

	claims, err := s.authenticate(r)
	if err != nil {
		writeError(w, http.StatusUnauthorized, CodeUnauthorized, err)
		return ""
	}
	switch {
	case p == PathStatus:
		switch {
		case r.Method != http.MethodGet:
			methodNotAllowed(w, http.MethodGet)
		case claims.Access != AccessAdmin || claims.Prefix != "":
			forbidden(w)
		default:
			writeJSON(w, http.StatusOK, s.Status())
		}
	case strings.HasPrefix(p, PathObjects):
		s.object(w, r, claims, strings.TrimPrefix(p, PathObjects))
	case strings.HasPrefix(p, PathTree):
		s.tree(w, r, claims, strings.TrimPrefix(p, PathTree))
	case strings.HasPrefix(p, PathList) || p == strings.TrimSuffix(PathList, "/"):
		s.list(w, r, claims, strings.TrimPrefix(strings.TrimPrefix(p, strings.TrimSuffix(PathList, "/")), "/"))
	default:
		writeError(w, http.StatusNotFound, CodeNotFound, errors.New("no such endpoint"))
	}
	return claims.Subject
}

func (s *Server) authenticate(r *http.Request) (Claims, error) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || token == "" {
		return Claims{}, errors.New("a bearer token is required")
	}
	return VerifyWithReader(s.Key, s.ReaderKey, token, time.Now())
}

func (s *Server) object(w http.ResponseWriter, r *http.Request, c Claims, key string) {
	if err := store.ValidateKey(key); err != nil {
		writeStoreError(w, err)
		return
	}
	switch r.Method {
	case http.MethodPut:
		if !c.AllowsWrite(key) {
			forbidden(w)
			return
		}
		s.put(w, r, key)
	case http.MethodGet:
		if !c.AllowsRead(key) {
			forbidden(w)
			return
		}
		s.get(w, r, key)
	case http.MethodHead:
		if !c.AllowsRead(key) {
			forbidden(w)
			return
		}
		obj, err := s.Store.Stat(r.Context(), key)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		objectHeaders(w, obj)
		w.WriteHeader(http.StatusOK)
	case http.MethodDelete:
		if !c.AllowsDelete(key) {
			forbidden(w)
			return
		}
		if err := s.Store.Delete(r.Context(), key); err != nil {
			writeStoreError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		methodNotAllowed(w, "GET, HEAD, PUT, DELETE")
	}
}

func (s *Server) put(w http.ResponseWriter, r *http.Request, key string) {
	if s.ReadOnly {
		writeStoreError(w, store.ErrReadOnly)
		return
	}
	// Wait for a free slot before the body is read: the client holds its
	// data back until the first read answers its "Expect: 100-continue".
	queue := time.NewTimer(s.QueueTimeout)
	defer queue.Stop()
	select {
	case s.uploads <- struct{}{}:
		defer func() { <-s.uploads }()
	case <-queue.C:
		w.Header().Set("Retry-After", "30")
		writeError(w, http.StatusServiceUnavailable, CodeBusy, errors.New("too many uploads are in progress"))
		return
	case <-r.Context().Done():
		return
	}

	body := &uploadBody{
		req:  r,
		hash: sha256.New(),
		idle: idleDeadline{set: http.NewResponseController(w).SetReadDeadline, timeout: s.IdleTimeout},
	}
	obj, err := s.Store.Put(r.Context(), key, body)
	if err != nil {
		switch {
		case errors.Is(err, errNoChecksum):
			writeError(w, http.StatusBadRequest, CodeBadRequest, errNoChecksum)
		case errors.Is(err, errChecksum):
			writeError(w, http.StatusUnprocessableEntity, CodeChecksum, errChecksum)
		default:
			writeStoreError(w, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, PutResult{
		Key: obj.Key, Size: obj.Size, Modified: obj.Modified,
		SHA256: hex.EncodeToString(body.hash.Sum(nil)),
	})
}

func (s *Server) get(w http.ResponseWriter, r *http.Request, key string) {
	rc, obj, err := s.Store.Get(r.Context(), key)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	defer rc.Close()
	objectHeaders(w, obj)
	w.WriteHeader(http.StatusOK)

	idle := idleDeadline{set: http.NewResponseController(w).SetWriteDeadline, timeout: s.IdleTimeout}
	buf := make([]byte, copyBufferSize)
	var sent int64
	for {
		n, rerr := rc.Read(buf)
		if n > 0 {
			idle.extend()
			if _, werr := w.Write(buf[:n]); werr != nil {
				return // the client went away
			}
			sent += int64(n)
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			s.Log.Error("reading from the storage failed", "key", key, "error", rerr.Error())
			break
		}
	}
	if sent != obj.Size {
		// The promised length was not delivered: abort the response so the
		// client sees a broken stream, never a short object that looks whole.
		panic(http.ErrAbortHandler)
	}
}

func (s *Server) tree(w http.ResponseWriter, r *http.Request, c Claims, prefix string) {
	if r.Method != http.MethodDelete {
		methodNotAllowed(w, http.MethodDelete)
		return
	}
	if prefix == "" {
		writeStoreError(w, store.ErrInvalidKey)
		return
	}
	if err := store.ValidateKey(prefix); err != nil {
		writeStoreError(w, err)
		return
	}
	if !c.AllowsDelete(prefix) {
		forbidden(w)
		return
	}
	n, err := s.Store.DeletePrefix(r.Context(), prefix)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, DeleteResult{Deleted: n})
}

func (s *Server) list(w http.ResponseWriter, r *http.Request, c Claims, prefix string) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, http.MethodGet)
		return
	}
	if err := store.ValidatePrefix(prefix); err != nil {
		writeStoreError(w, err)
		return
	}
	if !c.AllowsRead(prefix) {
		forbidden(w)
		return
	}
	listing, err := s.Store.List(r.Context(), prefix)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if listing.Objects == nil {
		listing.Objects = []store.Object{}
	}
	if listing.Prefixes == nil {
		listing.Prefixes = []string{}
	}
	writeJSON(w, http.StatusOK, listing)
}

// uploadBody reads the body of a PUT, hashes it and, at its end, compares
// the hash with the request's trailer. A mismatch surfaces as a read error,
// so that the store aborts the object instead of committing it.
type uploadBody struct {
	req  *http.Request
	hash hash.Hash
	idle idleDeadline
}

func (b *uploadBody) Read(p []byte) (int, error) {
	b.idle.extend()
	n, err := b.req.Body.Read(p)
	b.hash.Write(p[:n])
	if err == io.EOF {
		want := b.req.Trailer.Get(TrailerSHA256)
		switch {
		case want == "":
			return n, errNoChecksum
		case !strings.EqualFold(want, hex.EncodeToString(b.hash.Sum(nil))):
			return n, errChecksum
		}
	}
	return n, err
}

// idleDeadline pushes a connection deadline forward while data flows.
type idleDeadline struct {
	set     func(time.Time) error
	timeout time.Duration
	last    time.Time
}

func (d *idleDeadline) extend() {
	now := time.Now()
	if now.Sub(d.last) < time.Second {
		return
	}
	d.last = now
	_ = d.set(now.Add(d.timeout))
}

func objectHeaders(w http.ResponseWriter, obj store.Object) {
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(obj.Size, 10))
	w.Header().Set(HeaderModified, obj.Modified.UTC().Format(time.RFC3339Nano))
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code string, err error) {
	writeJSON(w, status, ErrorBody{Error: err.Error(), Code: code})
}

func forbidden(w http.ResponseWriter) {
	writeError(w, http.StatusForbidden, CodeForbidden, errors.New("the token does not allow this request"))
}

func methodNotAllowed(w http.ResponseWriter, allow string) {
	w.Header().Set("Allow", allow)
	writeError(w, http.StatusMethodNotAllowed, CodeBadRequest, errors.New("method not allowed"))
}

// writeStoreError maps an error of the store to a response.
func writeStoreError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrInvalidKey):
		writeError(w, http.StatusBadRequest, CodeInvalidKey, err)
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, CodeNotFound, err)
	case errors.Is(err, store.ErrReadOnly):
		writeError(w, http.StatusForbidden, CodeReadOnly, err)
	case errors.Is(err, store.ErrUnauthorized):
		writeError(w, http.StatusBadGateway, CodeDenied, err)
	case errors.Is(err, store.ErrUnavailable):
		writeError(w, http.StatusServiceUnavailable, CodeUnavailable, err)
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		// The client went away or stalled; nobody reads this response.
		writeError(w, http.StatusRequestTimeout, CodeBadRequest, err)
	default:
		writeError(w, http.StatusInternalServerError, CodeInternal, err)
	}
}

// statusRecorder remembers the status and size of a response for the log.
type statusRecorder struct {
	http.ResponseWriter
	status  int
	written int64
}

func (r *statusRecorder) WriteHeader(status int) {
	r.status = status
	r.ResponseWriter.WriteHeader(status)
}

func (r *statusRecorder) Write(p []byte) (int, error) {
	n, err := r.ResponseWriter.Write(p)
	r.written += int64(n)
	return n, err
}

// Unwrap lets http.ResponseController reach the connection's deadlines.
func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }
