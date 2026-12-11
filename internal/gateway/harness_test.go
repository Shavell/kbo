package gateway

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"io"
	"log/slog"
	"maps"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Shavell/kbo/internal/store"
	"github.com/Shavell/kbo/internal/store/fs"
)

// serveTLS serves h over TLS until the test ends.
//
// At the end it waits for every request the test sent to be answered,
// but not for the server's connections to close: net/http lingers 500 ms
// (rstAvoidanceDelay) before it closes a connection whose request body
// the handler did not read to the end, such as a refused PUT, and
// httptest.Server.Close waits for that. The linger only protects the
// answer on a real network; the server closes in the background instead.
// wrap, when set, wraps the server's listener.
func serveTLS(t *testing.T, h http.Handler, requests *inflight, wrap func(net.Listener) net.Listener) *httptest.Server {
	t.Helper()
	cert, err := gatewayCertificate()
	if err != nil {
		t.Fatal(err)
	}
	return serve(t, h, requests, func(h http.Handler) *httptest.Server {
		ts := httptest.NewUnstartedServer(h)
		if wrap != nil {
			ts.Listener = wrap(ts.Listener)
		}
		// As the gateway command serves: TLS 1.3, HTTP/1.1.
		ts.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13}
		ts.StartTLS()
		return ts
	})
}

// gatewayCertificate is the certificate of every gateway in the tests,
// made once per run. Its key is ECDSA P-256 like the keys the operator
// issues (internal/controller/pki.go); httptest's own RSA certificate
// costs a millisecond of CPU per handshake.
var gatewayCertificate = sync.OnceValues(func() (tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "kbo gateway tests"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IPAddresses:           []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback},
		DNSNames:              []string{"localhost"},
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, nil
})

// serveHTTP is serveTLS without TLS.
func serveHTTP(t *testing.T, h http.Handler) *httptest.Server {
	t.Helper()
	return serve(t, h, &inflight{}, httptest.NewServer)
}

func serve(t *testing.T, h http.Handler, requests *inflight, start func(http.Handler) *httptest.Server) *httptest.Server {
	t.Helper()
	ts := start(requests.track(h))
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
	return f.idle(timeout)
}

// idle waits until no request is being served, at most for timeout. It
// reports whether none is.
func (f *inflight) idle(timeout time.Duration) bool {
	done := make(chan struct{})
	go func() { f.wg.Wait(); close(done) }()
	select {
	case <-done:
		return true
	case <-time.After(timeout):
		return false
	}
}

// testGateway is a Server on a file store in a temporary directory,
// served over TLS like the gateway command serves it, with its clock at
// testNow and its key testKey.
type testGateway struct {
	url      string
	client   *http.Client // trusts the gateway's certificate
	ca       []byte       // the gateway's certificate, PEM-encoded
	storage  *storeSpy
	clock    *fakeClock
	log      *logRecorder
	server   *Server
	requests *inflight
}

// startGateway starts a gateway; configure may change its settings first.
func startGateway(t *testing.T, configure func(*Server)) *testGateway {
	t.Helper()
	return startGatewayOn(t, configure, nil)
}

// startGatewayOn is startGateway whose listener wrap wraps.
func startGatewayOn(t *testing.T, configure func(*Server), wrap func(net.Listener) net.Listener) *testGateway {
	t.Helper()
	back, err := fs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { back.Close() })
	gw := &testGateway{storage: &storeSpy{Store: back}, clock: &fakeClock{now: testNow}, log: &logRecorder{}, requests: &inflight{}}
	gw.server = &Server{Store: gw.storage, Key: testKey, Log: slog.New(gw.log), now: gw.clock.Now}
	if configure != nil {
		configure(gw.server)
	}
	ts := serveTLS(t, gw.server, gw.requests, wrap)
	gw.url = ts.URL
	// The client waits for "100 Continue" before it sends a body, as the
	// gateway's own client does.
	transport := ts.Client().Transport.(*http.Transport).Clone()
	transport.ExpectContinueTimeout = 10 * time.Second
	gw.client = &http.Client{Transport: transport}
	t.Cleanup(gw.client.CloseIdleConnections)
	gw.ca = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ts.Certificate().Raw})
	return gw
}

// token returns a token of the gateway's key for the subject "test",
// valid until testLater.
func token(t *testing.T, access Access, prefix string) string {
	t.Helper()
	token, err := Sign(testKey, Claims{Access: access, Prefix: prefix, Expires: testLater, Subject: "test"})
	if err != nil {
		t.Fatal(err)
	}
	return token
}

// request is a request of a test, written out.
type request struct {
	method        string
	path          string
	authorization string    // the Authorization header, when set
	body          io.Reader // sent chunked, after "Expect: 100-continue", so that it can carry a trailer
	sha256        string    // the X-Kbo-Sha256 trailer, when set
}

// answer is a response, compared whole: its status, the headers of the
// protocol, and its body. Values a test cannot know are replaced by their
// shape.
type answer struct {
	Status  int
	Header  map[string]string
	Body    string
	ReadErr string // the error reading the body ended with
}

// answerHeaders are the headers an answer keeps. Content-Length is kept
// only where the gateway sets it, on an object.
var answerHeaders = []string{"Allow", "Content-Length", "Content-Type", "Retry-After", HeaderModified}

// send sends a request to the gateway and reads its answer.
func (gw *testGateway) send(t *testing.T, r request) answer {
	t.Helper()
	a, err := gw.do(r)
	if err != nil {
		t.Fatalf("%s %s: %v", r.method, r.path, err)
	}
	return a
}

// do is send for a goroutine of its own.
func (gw *testGateway) do(r request) (answer, error) {
	req, err := http.NewRequestWithContext(context.Background(), r.method, gw.url+r.path, nil)
	if err != nil {
		return answer{}, err
	}
	if r.authorization != "" {
		req.Header.Set("Authorization", r.authorization)
	}
	if r.body != nil {
		req.Body = io.NopCloser(r.body)
		req.ContentLength = -1
		req.Header.Set("Expect", "100-continue")
	}
	if r.sha256 != "" {
		req.Trailer = http.Header{TrailerSHA256: {r.sha256}}
	}
	resp, err := gw.client.Do(req)
	if err != nil {
		return answer{}, err
	}
	defer resp.Body.Close()
	return answerOf(resp), nil
}

// put stores an object through the gateway's own route, with an admin
// token.
func (gw *testGateway) put(t *testing.T, key, body string) {
	t.Helper()
	got := gw.send(t, request{
		method: http.MethodPut, path: "/v1/objects/" + key, authorization: "Bearer " + adminToken,
		body: strings.NewReader(body), sha256: sha256Hex(body),
	})
	if got.Status != http.StatusOK {
		t.Fatalf("storing %s: %+v", key, got)
	}
}

// finished waits until the gateway has finished serving the requests it
// received, such as one whose client went away.
func (gw *testGateway) finished(t *testing.T) {
	t.Helper()
	if !gw.requests.idle(10 * time.Second) {
		t.Fatal("the gateway is still serving a request after 10 s")
	}
}

// get reads an object back through the gateway, with an admin token.
func (gw *testGateway) get(t *testing.T, key string) answer {
	t.Helper()
	return gw.send(t, request{method: http.MethodGet, path: "/v1/objects/" + key, authorization: "Bearer " + adminToken})
}

// probe makes the gateway probe its storage, as RunProbes does in the
// gateway command.
func (gw *testGateway) probe(t *testing.T) {
	t.Helper()
	gw.server.Probe(t.Context())
}

var (
	rfc3339      = regexp.MustCompile(`^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d+)?(Z|[+-]\d\d:\d\d)$`)
	jsonModified = regexp.MustCompile(`"modified":"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d+)?(Z|[+-]\d\d:\d\d)"`)
)

// aTime is the shape of a time a test cannot know.
const aTime = "<RFC 3339 time>"

func answerOf(resp *http.Response) answer {
	a := answer{Status: resp.StatusCode}
	for _, name := range answerHeaders {
		if v := resp.Header.Get(name); v != "" {
			if a.Header == nil {
				a.Header = map[string]string{}
			}
			if name == HeaderModified && rfc3339.MatchString(v) {
				v = aTime
			}
			a.Header[name] = v
		}
	}
	if a.Header["Content-Type"] != "application/octet-stream" {
		delete(a.Header, "Content-Length") // set by net/http
	}
	data, err := io.ReadAll(resp.Body)
	a.Body = jsonModified.ReplaceAllString(string(data), `"modified":"`+aTime+`"`)
	a.ReadErr = errorText(err)
	return a
}

// with returns the answer with one more header.
func (a answer) with(name, value string) answer {
	header := map[string]string{name: value}
	maps.Copy(header, a.Header)
	a.Header = header
	return a
}

// jsonAnswer is the answer with a JSON document.
func jsonAnswer(status int, body string) answer {
	return answer{Status: status, Header: map[string]string{"Content-Type": "application/json"}, Body: body}
}

// errorAnswer is the answer with an error document.
func errorAnswer(status int, code, message string) answer {
	data, err := json.Marshal(ErrorBody{Error: message, Code: code})
	if err != nil {
		panic(err)
	}
	return jsonAnswer(status, string(data)+"\n")
}

// textAnswer is the answer with a line of text.
func textAnswer(status int, body string) answer {
	return answer{Status: status, Header: map[string]string{"Content-Type": "text/plain; charset=utf-8"}, Body: body}
}

// objectAnswer is the answer to a GET of an object.
func objectAnswer(body string) answer {
	return answer{
		Status: http.StatusOK,
		Header: map[string]string{
			"Content-Type": "application/octet-stream", "Content-Length": strconv.Itoa(len(body)), HeaderModified: aTime,
		},
		Body: body,
	}
}

// notFound is the answer to a GET of a missing object.
func notFound(key string) answer {
	return errorAnswer(http.StatusNotFound, CodeNotFound, "object not found: openat "+key+": no such file or directory")
}

// Answers that do not depend on the request.
var (
	noTokenAnswer   = errorAnswer(http.StatusUnauthorized, CodeUnauthorized, "a bearer token is required")
	forbiddenAnswer = errorAnswer(http.StatusForbidden, CodeForbidden, "the token does not allow this request")
	readOnlyAnswer  = errorAnswer(http.StatusForbidden, CodeReadOnly, "storage is read-only")
)

// storeSpy wraps a store. Once fail is called it fails every call with
// that error, and it records each call, as its method and key.
type storeSpy struct {
	store.Store
	mu    sync.Mutex
	err   error
	calls []storeCall
}

// storeCall is a call of a store's method.
type storeCall struct{ method, key string }

func (s *storeSpy) fail(err error) { s.mu.Lock(); s.err = err; s.mu.Unlock() }

func (s *storeSpy) call(method, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, storeCall{method, key})
	return s.err
}

// changed returns the changes the store was asked for, with the random
// part of a probe's key replaced by its shape.
func (s *storeSpy) changed() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, c := range s.calls {
		if c.method == "Put" || c.method == "Delete" || c.method == "DeletePrefix" {
			out = append(out, c.method+" "+probeKey.ReplaceAllString(c.key, store.ProbeDir+"/<nonce>"))
		}
	}
	return out
}

// asked returns the methods the store was called with for key. A key the
// gateway refuses must never reach the storage, whose own checks may be
// weaker than the gateway's.
func (s *storeSpy) asked(key string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, c := range s.calls {
		if c.key == key {
			out = append(out, c.method)
		}
	}
	return out
}

var probeKey = regexp.MustCompile(regexp.QuoteMeta(store.ProbeDir) + `/[0-9a-f]{32}`)

func (s *storeSpy) Put(ctx context.Context, key string, r io.Reader) (store.Object, error) {
	if err := s.call("Put", key); err != nil {
		return store.Object{}, err
	}
	return s.Store.Put(ctx, key, r)
}

func (s *storeSpy) Get(ctx context.Context, key string) (io.ReadCloser, store.Object, error) {
	if err := s.call("Get", key); err != nil {
		return nil, store.Object{}, err
	}
	return s.Store.Get(ctx, key)
}

func (s *storeSpy) Stat(ctx context.Context, key string) (store.Object, error) {
	if err := s.call("Stat", key); err != nil {
		return store.Object{}, err
	}
	return s.Store.Stat(ctx, key)
}

func (s *storeSpy) Delete(ctx context.Context, key string) error {
	if err := s.call("Delete", key); err != nil {
		return err
	}
	return s.Store.Delete(ctx, key)
}

func (s *storeSpy) DeletePrefix(ctx context.Context, prefix string) (int, error) {
	if err := s.call("DeletePrefix", prefix); err != nil {
		return 0, err
	}
	return s.Store.DeletePrefix(ctx, prefix)
}

func (s *storeSpy) List(ctx context.Context, prefix string) (store.Listing, error) {
	if err := s.call("List", prefix); err != nil {
		return store.Listing{}, err
	}
	return s.Store.List(ctx, prefix)
}

// fakeClock is a clock a test sets.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.now }

func (c *fakeClock) set(t time.Time) { c.mu.Lock(); c.now = t; c.mu.Unlock() }

// logRecorder is a slog handler that keeps what is logged.
type logRecorder struct {
	mu      sync.Mutex
	records []logLine
}

// logLine is a logged line, compared whole.
type logLine struct {
	Level   slog.Level
	Message string
	Attrs   map[string]string
}

func (h *logRecorder) Enabled(context.Context, slog.Level) bool { return true }
func (h *logRecorder) WithAttrs([]slog.Attr) slog.Handler       { return h }
func (h *logRecorder) WithGroup(string) slog.Handler            { return h }

func (h *logRecorder) Handle(_ context.Context, r slog.Record) error {
	line := logLine{Level: r.Level, Message: r.Message}
	r.Attrs(func(a slog.Attr) bool {
		if line.Attrs == nil {
			line.Attrs = map[string]string{}
		}
		line.Attrs[a.Key] = a.Value.String()
		return true
	})
	h.mu.Lock()
	h.records = append(h.records, line)
	h.mu.Unlock()
	return nil
}

// lines returns the lines logged so far.
func (h *logRecorder) lines() []logLine {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]logLine(nil), h.records...)
}
