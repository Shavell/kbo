package gateway

import (
	"bytes"
	"context"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Shavell/kbo/internal/store"
	"github.com/Shavell/kbo/internal/store/fs"
	"github.com/Shavell/kbo/internal/store/storetest"
)

// fixture is a gateway on a file store in a temporary directory, served
// over TLS like a real one.
type fixture struct {
	t      *testing.T
	server *Server
	ts     *httptest.Server
	key    []byte
	ca     []byte
	back   store.Store
}

func newFixture(t *testing.T, configure func(*Server)) *fixture {
	t.Helper()
	back, err := fs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { back.Close() })
	key, err := NewKey()
	if err != nil {
		t.Fatal(err)
	}
	srv := &Server{Store: back, Key: key}
	if configure != nil {
		configure(srv)
	}
	ts := httptest.NewTLSServer(srv)
	t.Cleanup(ts.Close)
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ts.Certificate().Raw})
	return &fixture{t: t, server: srv, ts: ts, key: key, ca: ca, back: back}
}

// client returns a client whose token grants access below prefix.
func (f *fixture) client(access Access, prefix string) *Client {
	f.t.Helper()
	token, err := Sign(f.key, Claims{Access: access, Prefix: prefix, Expires: time.Now().Add(time.Hour).Unix(), Subject: "test"})
	if err != nil {
		f.t.Fatal(err)
	}
	return f.clientWithToken(token)
}

func (f *fixture) clientWithToken(token string) *Client {
	f.t.Helper()
	c, err := NewClient(f.ts.URL, token, f.ca)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(c.Close)
	return c
}

func TestClientConformsToTheStoreContract(t *testing.T) {
	storetest.Run(t, func(t *testing.T) store.Store {
		return newFixture(t, nil).client(AccessAdmin, "")
	}, storetest.Options{})
}

func TestRequestsWithoutAValidTokenAreRefused(t *testing.T) {
	f := newFixture(t, nil)
	ctx := context.Background()
	other, _ := NewKey()
	forged, _ := Sign(other, Claims{Access: AccessAdmin, Expires: time.Now().Add(time.Hour).Unix()})
	expired, _ := Sign(f.key, Claims{Access: AccessAdmin, Expires: time.Now().Add(-time.Minute).Unix()})

	for name, token := range map[string]string{"no token": "", "garbage": "abc.def", "another key": forged, "expired": expired} {
		c := f.clientWithToken(token)
		if _, err := c.Put(ctx, "backups/b1/x", strings.NewReader("data")); !errors.Is(err, ErrToken) {
			t.Errorf("%s: Put = %v, want ErrToken", name, err)
		}
		if _, _, err := c.Get(ctx, "backups/b1/x"); !errors.Is(err, ErrToken) {
			t.Errorf("%s: Get = %v, want ErrToken", name, err)
		}
		if _, err := c.Stat(ctx, "backups/b1/x"); !errors.Is(err, ErrToken) {
			t.Errorf("%s: Stat = %v, want ErrToken", name, err)
		}
		if _, err := c.List(ctx, ""); !errors.Is(err, ErrToken) {
			t.Errorf("%s: List = %v, want ErrToken", name, err)
		}
		if err := c.Delete(ctx, "backups/b1/x"); !errors.Is(err, ErrToken) {
			t.Errorf("%s: Delete = %v, want ErrToken", name, err)
		}
		if _, err := c.Status(ctx); !errors.Is(err, ErrToken) {
			t.Errorf("%s: Status = %v, want ErrToken", name, err)
		}
	}
	if listing, _ := f.back.List(ctx, ""); len(listing.Prefixes)+len(listing.Objects) != 0 {
		t.Fatalf("a refused request stored something: %+v", listing)
	}
}

func TestAWriteTokenStoresOnlyBelowItsPrefixAndCannotReadBack(t *testing.T) {
	f := newFixture(t, nil)
	ctx := context.Background()
	const prefix = "backups/b1/volumes/shop/data"
	writer := f.client(AccessWrite, prefix)

	if _, err := writer.Put(ctx, prefix+"/data.tar.zst.00000", strings.NewReader("chunk")); err != nil {
		t.Fatalf("Put below the prefix: %v", err)
	}
	for _, key := range []string{
		"backups/b1/volumes/shop/other/data.tar.zst.00000", // another volume of the same backup
		"backups/b1/kbo-backup.json",                       // the index of its own backup
		"backups/b2/kbo-backup.json",                       // another backup
		prefix + "-evil/data.tar.zst.00000",                // a sibling with the same leading characters
	} {
		if _, err := writer.Put(ctx, key, strings.NewReader("x")); !errors.Is(err, ErrToken) {
			t.Errorf("Put(%q) with a token for %q = %v, want ErrToken", key, prefix, err)
		}
		if _, err := f.back.Stat(ctx, key); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("the refused Put(%q) stored an object", key)
		}
	}
	if _, _, err := writer.Get(ctx, prefix+"/data.tar.zst.00000"); !errors.Is(err, ErrToken) {
		t.Errorf("Get with a write token = %v, want ErrToken", err)
	}
	if _, err := writer.Stat(ctx, prefix+"/data.tar.zst.00000"); !errors.Is(err, ErrToken) {
		t.Errorf("Stat with a write token = %v, want ErrToken", err)
	}
	if _, err := writer.List(ctx, prefix); !errors.Is(err, ErrToken) {
		t.Errorf("List with a write token = %v, want ErrToken", err)
	}
	if err := writer.Delete(ctx, prefix+"/data.tar.zst.00000"); !errors.Is(err, ErrToken) {
		t.Errorf("Delete with a write token = %v, want ErrToken", err)
	}
	if _, err := writer.DeletePrefix(ctx, prefix); !errors.Is(err, ErrToken) {
		t.Errorf("DeletePrefix with a write token = %v, want ErrToken", err)
	}
}

func TestAReadTokenReadsOnlyBelowItsPrefixAndCannotChangeAnything(t *testing.T) {
	f := newFixture(t, nil)
	ctx := context.Background()
	admin := f.client(AccessAdmin, "")
	for _, key := range []string{"backups/b1/manifests/artifact.json", "backups/b2/manifests/artifact.json"} {
		if _, err := admin.Put(ctx, key, strings.NewReader(key)); err != nil {
			t.Fatal(err)
		}
	}
	reader := f.client(AccessRead, "backups/b1")

	r, _, err := reader.Get(ctx, "backups/b1/manifests/artifact.json")
	if err != nil {
		t.Fatalf("Get below the prefix: %v", err)
	}
	r.Close()
	if listing, err := reader.List(ctx, "backups/b1"); err != nil || len(listing.Prefixes) != 1 {
		t.Errorf("List of the token's prefix = %+v, %v, want one prefix", listing, err)
	}
	if _, _, err := reader.Get(ctx, "backups/b2/manifests/artifact.json"); !errors.Is(err, ErrToken) {
		t.Errorf("Get outside the prefix = %v, want ErrToken", err)
	}
	if _, err := reader.List(ctx, "backups"); !errors.Is(err, ErrToken) {
		t.Errorf("List above the prefix = %v, want ErrToken", err)
	}
	if _, err := reader.List(ctx, ""); !errors.Is(err, ErrToken) {
		t.Errorf("List of the root = %v, want ErrToken", err)
	}
	if _, err := reader.Put(ctx, "backups/b1/manifests/artifact.json", strings.NewReader("x")); !errors.Is(err, ErrToken) {
		t.Errorf("Put with a read token = %v, want ErrToken", err)
	}
	if err := reader.Delete(ctx, "backups/b1/manifests/artifact.json"); !errors.Is(err, ErrToken) {
		t.Errorf("Delete with a read token = %v, want ErrToken", err)
	}
	if _, err := reader.Status(ctx); !errors.Is(err, ErrToken) {
		t.Errorf("Status with a read token = %v, want ErrToken", err)
	}
}

func TestTheReaderKeySignsOnlyReadTokens(t *testing.T) {
	readerKey, err := NewKey()
	if err != nil {
		t.Fatal(err)
	}
	f := newFixture(t, func(s *Server) { s.ReaderKey = readerKey })
	ctx := context.Background()
	if _, err := f.client(AccessAdmin, "").Put(ctx, "backups/b1/x", strings.NewReader("data")); err != nil {
		t.Fatal(err)
	}
	sign := func(access Access) *Client {
		token, err := Sign(readerKey, Claims{Access: access, Prefix: "backups/b1", Expires: time.Now().Add(time.Hour).Unix(), Subject: "reader"})
		if err != nil {
			t.Fatal(err)
		}
		return f.clientWithToken(token)
	}
	r, _, err := sign(AccessRead).Get(ctx, "backups/b1/x")
	if err != nil {
		t.Fatalf("Get with a read token of the reader key: %v", err)
	}
	r.Close()
	if _, err := sign(AccessWrite).Put(ctx, "backups/b1/y", strings.NewReader("x")); !errors.Is(err, ErrToken) {
		t.Errorf("Put with a write token of the reader key = %v, want ErrToken", err)
	}
	if err := sign(AccessAdmin).Delete(ctx, "backups/b1/x"); !errors.Is(err, ErrToken) {
		t.Errorf("Delete with an admin token of the reader key = %v, want ErrToken", err)
	}
}

func TestAnAdminTokenWithAPrefixCannotLeaveIt(t *testing.T) {
	f := newFixture(t, nil)
	ctx := context.Background()
	root := f.client(AccessAdmin, "")
	if _, err := root.Put(ctx, "backups/b2/kbo-backup.json", strings.NewReader("x")); err != nil {
		t.Fatal(err)
	}
	scoped := f.client(AccessAdmin, "backups/b1")
	if _, err := scoped.DeletePrefix(ctx, "backups/b2"); !errors.Is(err, ErrToken) {
		t.Errorf("DeletePrefix outside the prefix = %v, want ErrToken", err)
	}
	if _, err := scoped.DeletePrefix(ctx, "backups"); !errors.Is(err, ErrToken) {
		t.Errorf("DeletePrefix above the prefix = %v, want ErrToken", err)
	}
	if _, err := scoped.Status(ctx); !errors.Is(err, ErrToken) {
		t.Errorf("Status with a prefixed admin token = %v, want ErrToken", err)
	}
	if _, err := root.Stat(ctx, "backups/b2/kbo-backup.json"); err != nil {
		t.Fatalf("the object outside the prefix is gone: %v", err)
	}
}

// rawPut sends a PUT whose trailer is chosen by the test.
func (f *fixture) rawPut(key, body string, trailer *string) *http.Response {
	f.t.Helper()
	token, _ := Sign(f.key, Claims{Access: AccessAdmin, Expires: time.Now().Add(time.Hour).Unix()})
	req, err := http.NewRequest(http.MethodPut, f.ts.URL+PathObjects+key, io.NopCloser(strings.NewReader(body)))
	if err != nil {
		f.t.Fatal(err)
	}
	req.ContentLength = -1
	req.Header.Set("Authorization", "Bearer "+token)
	if trailer != nil {
		req.Trailer = http.Header{TrailerSHA256: {*trailer}}
	}
	resp, err := f.ts.Client().Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func TestPutWithAWrongChecksumStoresNothing(t *testing.T) {
	f := newFixture(t, nil)
	wrong := strings.Repeat("0", 64)
	resp := f.rawPut("backups/b1/x", "the body", &wrong)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422", resp.StatusCode)
	}
	if _, err := f.back.Stat(context.Background(), "backups/b1/x"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a PUT with a wrong checksum stored the object (%v)", err)
	}
}

func TestPutWithoutAChecksumStoresNothing(t *testing.T) {
	f := newFixture(t, nil)
	resp := f.rawPut("backups/b1/x", "the body", nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", resp.StatusCode)
	}
	if _, err := f.back.Stat(context.Background(), "backups/b1/x"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a PUT without a checksum stored the object (%v)", err)
	}
}

func TestPutThatBreaksOffStoresNothing(t *testing.T) {
	f := newFixture(t, nil)
	ctx := context.Background()
	c := f.client(AccessAdmin, "")
	broken := errors.New("the volume vanished")
	src := io.MultiReader(bytes.NewReader(make([]byte, 600<<10)), failingReader{broken})
	if _, err := c.Put(ctx, "backups/b1/volumes/shop/data/data.tar.zst.00000", src); !errors.Is(err, broken) {
		t.Fatalf("Put = %v, want the source's error", err)
	}
	// The server notices the broken request a moment after the client does.
	deadline := time.Now().Add(5 * time.Second)
	for {
		listing, err := f.back.List(ctx, "backups/b1/volumes/shop/data")
		if err != nil {
			t.Fatal(err)
		}
		if len(listing.Objects) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("a broken PUT left an object: %+v", listing.Objects)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestInvalidKeysAreRefusedByTheServerItself(t *testing.T) {
	f := newFixture(t, nil)
	token, _ := Sign(f.key, Claims{Access: AccessAdmin, Expires: time.Now().Add(time.Hour).Unix()})
	for _, path := range []string{
		PathObjects + "a/../../etc/passwd",
		PathObjects + "a//b",
		PathObjects + "%2e%2e/secret",
		PathObjects + "a%2f..%2fb",
		PathObjects,
		PathTree,
		PathTree + "..",
		PathList + "../x",
	} {
		method := http.MethodGet
		if strings.HasPrefix(path, PathTree) {
			method = http.MethodDelete
		}
		req, err := http.NewRequest(method, f.ts.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := f.ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s %s: status = %d, want 400", method, path, resp.StatusCode)
		}
	}
}

func TestAReadOnlyGatewayRefusesChanges(t *testing.T) {
	f := newFixture(t, func(s *Server) { s.ReadOnly = true })
	ctx := context.Background()
	if _, err := f.back.Put(ctx, "backups/b1/kbo-backup.json", strings.NewReader("index")); err != nil {
		t.Fatal(err)
	}
	c := f.client(AccessAdmin, "")
	if _, err := c.Put(ctx, "backups/b2/kbo-backup.json", strings.NewReader("x")); !errors.Is(err, store.ErrReadOnly) {
		t.Errorf("Put = %v, want ErrReadOnly", err)
	}
	if err := c.Delete(ctx, "backups/b1/kbo-backup.json"); !errors.Is(err, store.ErrReadOnly) {
		t.Errorf("Delete = %v, want ErrReadOnly", err)
	}
	if _, err := c.DeletePrefix(ctx, "backups/b1"); !errors.Is(err, store.ErrReadOnly) {
		t.Errorf("DeletePrefix = %v, want ErrReadOnly", err)
	}
	r, _, err := c.Get(ctx, "backups/b1/kbo-backup.json")
	if err != nil {
		t.Fatalf("Get on a read-only gateway: %v", err)
	}
	r.Close()

	status := f.server.Probe(ctx)
	if !status.Ready || !status.ReadOnly {
		t.Fatalf("probe of a read-only gateway = %+v, want ready and read-only", status)
	}
	if listing, _ := f.back.List(ctx, store.ProbeDir); len(listing.Objects) != 0 {
		t.Fatal("the probe of a read-only gateway wrote to the storage")
	}
}

func TestStatusReportsTheLastProbe(t *testing.T) {
	failing := &switchableStore{}
	f := newFixture(t, func(s *Server) { failing.Store = s.Store; s.Store = failing })
	ctx := context.Background()
	admin := f.client(AccessAdmin, "")

	status, err := admin.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if status.Ready {
		t.Fatal("a gateway that never probed its storage reports ready")
	}
	if code := f.readyz(); code != http.StatusServiceUnavailable {
		t.Fatalf("/readyz before the first probe = %d, want 503", code)
	}

	f.server.Probe(ctx)
	if status, _ := admin.Status(ctx); !status.Ready || status.Message != "" {
		t.Fatalf("status after a good probe = %+v, want ready", status)
	}
	if code := f.readyz(); code != http.StatusOK {
		t.Fatalf("/readyz after a good probe = %d, want 200", code)
	}

	failing.fail(errors.New("bucket kbo not found"))
	f.server.Probe(ctx)
	status, _ = admin.Status(ctx)
	if status.Ready || !strings.Contains(status.Message, "bucket kbo not found") {
		t.Fatalf("status after a failed probe = %+v, want not ready with the storage's error", status)
	}
	if code := f.readyz(); code != http.StatusServiceUnavailable {
		t.Fatalf("/readyz after a failed probe = %d, want 503", code)
	}
}

func (f *fixture) readyz() int {
	f.t.Helper()
	resp, err := f.ts.Client().Get(f.ts.URL + PathReadyz)
	if err != nil {
		f.t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func TestStorageErrorsReachTheClientAsStoreErrors(t *testing.T) {
	failing := &switchableStore{}
	f := newFixture(t, func(s *Server) { failing.Store = s.Store; s.Store = failing })
	ctx := context.Background()
	c := f.client(AccessAdmin, "")

	failing.fail(store.ErrUnauthorized)
	if _, err := c.List(ctx, ""); !errors.Is(err, store.ErrUnauthorized) {
		t.Errorf("List while the storage refuses the credentials = %v, want ErrUnauthorized", err)
	}
	if _, err := c.Stat(ctx, "a"); !errors.Is(err, store.ErrUnauthorized) {
		t.Errorf("Stat while the storage refuses the credentials = %v, want ErrUnauthorized", err)
	}
	failing.fail(store.ErrUnavailable)
	if _, err := c.Put(ctx, "a", strings.NewReader("x")); !errors.Is(err, store.ErrUnavailable) {
		t.Errorf("Put while the storage is down = %v, want ErrUnavailable", err)
	}
	if _, err := c.Stat(ctx, "a"); !errors.Is(err, store.ErrUnavailable) {
		t.Errorf("Stat while the storage is down = %v, want ErrUnavailable", err)
	}
}

func TestAnUnreachableGatewayIsUnavailable(t *testing.T) {
	f := newFixture(t, nil)
	c := f.client(AccessAdmin, "")
	f.ts.Close()
	if _, err := c.List(context.Background(), ""); !errors.Is(err, store.ErrUnavailable) {
		t.Fatalf("List on a stopped gateway = %v, want ErrUnavailable", err)
	}
}

func TestWaitReadyWaitsForTheStorageOfARestartedGateway(t *testing.T) {
	f := newFixture(t, nil)
	c := f.client(AccessWrite, "backups/b1")
	ctx := context.Background()

	// Never probed: not ready.
	err := c.WaitReady(ctx, 300*time.Millisecond, 50*time.Millisecond)
	if !errors.Is(err, store.ErrUnavailable) || !strings.Contains(err.Error(), "not ready after") {
		t.Fatalf("WaitReady before the first probe = %v, want ErrUnavailable after the timeout", err)
	}

	go func() {
		time.Sleep(200 * time.Millisecond)
		f.server.Probe(ctx)
	}()
	if err := c.WaitReady(ctx, 10*time.Second, 50*time.Millisecond); err != nil {
		t.Fatalf("WaitReady while the gateway becomes ready = %v", err)
	}

	f.ts.Close()
	if err := c.WaitReady(ctx, 200*time.Millisecond, 50*time.Millisecond); !errors.Is(err, store.ErrUnavailable) {
		t.Fatalf("WaitReady on a stopped gateway = %v, want ErrUnavailable", err)
	}
}

func TestTheClientTrustsOnlyTheGivenCertificate(t *testing.T) {
	f := newFixture(t, nil)
	other := httptest.NewTLSServer(http.NotFoundHandler())
	defer other.Close()
	otherCA := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: other.Certificate().Raw})
	// httptest servers share one built-in certificate, so trust is checked
	// against a certificate that is certainly not the server's.
	if bytes.Equal(otherCA, f.ca) {
		otherCA = []byte(unrelatedCertificate)
	}
	token, _ := Sign(f.key, Claims{Access: AccessAdmin, Expires: time.Now().Add(time.Hour).Unix()})
	c, err := NewClient(f.ts.URL, token, otherCA)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.List(context.Background(), ""); !errors.Is(err, store.ErrUnavailable) {
		t.Fatalf("List through a client that trusts another certificate = %v, want ErrUnavailable", err)
	}
	if _, err := NewClient(f.ts.URL, token, nil); err == nil {
		t.Fatal("NewClient accepted an https URL without a certificate to trust")
	}
}

func TestUploadsBeyondTheLimitAreRefusedAsBusy(t *testing.T) {
	f := newFixture(t, func(s *Server) { s.MaxUploads = 1; s.QueueTimeout = 200 * time.Millisecond })
	ctx := context.Background()
	c := f.client(AccessAdmin, "")

	first := newBlockingReader([]byte("first"))
	done := make(chan error, 1)
	go func() {
		_, err := c.Put(ctx, "a/first", first)
		done <- err
	}()
	first.waitUntilRead(t)

	if _, err := c.Put(ctx, "a/second", strings.NewReader("second")); !errors.Is(err, store.ErrUnavailable) {
		t.Errorf("Put while the only upload slot is taken = %v, want ErrUnavailable", err)
	}
	first.release()
	if err := <-done; err != nil {
		t.Fatalf("the first upload failed: %v", err)
	}
	if _, err := c.Put(ctx, "a/third", strings.NewReader("third")); err != nil {
		t.Fatalf("Put after the slot was freed: %v", err)
	}
}

func TestADownloadThatBreaksOffIsNotMistakenForAShortObject(t *testing.T) {
	f := newFixture(t, func(s *Server) { s.Store = truncatingStore{s.Store} })
	ctx := context.Background()
	if _, err := f.back.Put(ctx, "a/object", bytes.NewReader(make([]byte, 1<<20))); err != nil {
		t.Fatal(err)
	}
	c := f.client(AccessAdmin, "")
	r, obj, err := c.Get(ctx, "a/object")
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	n, err := io.Copy(io.Discard, r)
	if err == nil {
		t.Fatalf("reading a download that broke off after %d of %d bytes reported no error", n, obj.Size)
	}
}

// failingReader fails every Read.
type failingReader struct{ err error }

func (r failingReader) Read([]byte) (int, error) { return 0, r.err }

// switchableStore fails every call with a chosen error once fail was called.
type switchableStore struct {
	store.Store
	mu  sync.Mutex
	err error
}

func (s *switchableStore) fail(err error) { s.mu.Lock(); s.err = err; s.mu.Unlock() }
func (s *switchableStore) failure() error { s.mu.Lock(); defer s.mu.Unlock(); return s.err }

func (s *switchableStore) Put(ctx context.Context, key string, r io.Reader) (store.Object, error) {
	if err := s.failure(); err != nil {
		return store.Object{}, err
	}
	return s.Store.Put(ctx, key, r)
}

func (s *switchableStore) Get(ctx context.Context, key string) (io.ReadCloser, store.Object, error) {
	if err := s.failure(); err != nil {
		return nil, store.Object{}, err
	}
	return s.Store.Get(ctx, key)
}

func (s *switchableStore) Stat(ctx context.Context, key string) (store.Object, error) {
	if err := s.failure(); err != nil {
		return store.Object{}, err
	}
	return s.Store.Stat(ctx, key)
}

func (s *switchableStore) List(ctx context.Context, prefix string) (store.Listing, error) {
	if err := s.failure(); err != nil {
		return store.Listing{}, err
	}
	return s.Store.List(ctx, prefix)
}

// truncatingStore delivers only the first half of every object.
type truncatingStore struct{ store.Store }

func (s truncatingStore) Get(ctx context.Context, key string) (io.ReadCloser, store.Object, error) {
	r, obj, err := s.Store.Get(ctx, key)
	if err != nil {
		return nil, obj, err
	}
	return struct {
		io.Reader
		io.Closer
	}{io.MultiReader(io.LimitReader(r, obj.Size/2), failingReader{errors.New("stale file handle")}), r}, obj, nil
}

// blockingReader delivers its data and then blocks until released.
type blockingReader struct {
	data     []byte
	read     chan struct{}
	released chan struct{}
	once     sync.Once
}

func newBlockingReader(data []byte) *blockingReader {
	return &blockingReader{data: data, read: make(chan struct{}), released: make(chan struct{})}
}

func (r *blockingReader) Read(p []byte) (int, error) {
	if len(r.data) > 0 {
		n := copy(p, r.data)
		r.data = r.data[n:]
		return n, nil
	}
	r.once.Do(func() { close(r.read) })
	<-r.released
	return 0, io.EOF
}

func (r *blockingReader) waitUntilRead(t *testing.T) {
	t.Helper()
	select {
	case <-r.read:
	case <-time.After(10 * time.Second):
		t.Fatal("the upload never started")
	}
}

func (r *blockingReader) release() { close(r.released) }

// unrelatedCertificate is a self-signed certificate no server in these
// tests uses.
const unrelatedCertificate = `-----BEGIN CERTIFICATE-----
MIIBhTCCASugAwIBAgIQIRi6zePL6mKjOipn+dNuaTAKBggqhkjOPQQDAjASMRAw
DgYDVQQKEwdBY21lIENvMB4XDTE3MTAyMDE5NDMwNloXDTE4MTAyMDE5NDMwNlow
EjEQMA4GA1UEChMHQWNtZSBDbzBZMBMGByqGSM49AgEGCCqGSM49AwEHA0IABD0d
7VNhbWvZLWPuj/RtHFjvtJBEwOkhbN/BnnE8rnZR8+sbwnc/KhCk3FhnpHZnQz7B
5aETbbIgmuvewdjvSBSjYzBhMA4GA1UdDwEB/wQEAwICpDATBgNVHSUEDDAKBggr
BgEFBQcDATAPBgNVHRMBAf8EBTADAQH/MCkGA1UdEQQiMCCCDmxvY2FsaG9zdDo1
NDUzgg4xMjcuMC4wLjE6NTQ1MzAKBggqhkjOPQQDAgNIADBFAiEA2zpJEPQyz6/l
Wf86aX6PepsntZv2GYlA5UpabfT2EZICICpJ5h/iI+i341gBmLiAFQOyTDT+/wQc
6MF9+Yw1Yy0t
-----END CERTIFICATE-----
`
