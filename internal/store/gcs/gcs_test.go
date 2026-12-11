package gcs

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/api/googleapi"
	raw "google.golang.org/api/storage/v1"

	"filippo.io/age"

	"github.com/Shavell/kbo/internal/gateway/gatewaytest"
	"github.com/Shavell/kbo/internal/store"
	"github.com/Shavell/kbo/internal/store/crypt"
	"github.com/Shavell/kbo/internal/store/storetest"
)

// serviceAccountKey returns the JSON key of a made-up service account
// whose tokens come from tokenURI.
func serviceAccountKey(t testing.TB, tokenURI string) []byte {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(map[string]string{
		"type":           "service_account",
		"project_id":     "kbo-test",
		"private_key_id": "0123456789abcdef",
		"private_key":    string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})),
		"client_email":   "kbo-backups@kbo-test.iam.gserviceaccount.com",
		"client_id":      "123456789",
		"token_uri":      tokenURI,
	})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestParseServiceAccountKey(t *testing.T) {
	good := serviceAccountKey(t, "https://oauth2.googleapis.com/token")
	key, err := ParseServiceAccountKey(good)
	if err != nil || key.ClientEmail != "kbo-backups@kbo-test.iam.gserviceaccount.com" {
		t.Fatalf("ParseServiceAccountKey = %+v, %v", key, err)
	}
	for name, data := range map[string]string{
		"not JSON":               "-----BEGIN PRIVATE KEY-----",
		"another credential":     `{"type": "external_account", "credential_source": {"executable": {"command": "/bin/sh"}}}`,
		"a user's refresh token": `{"type": "authorized_user", "client_id": "x", "refresh_token": "y"}`,
		"no account":             `{"type": "service_account", "private_key": "-----BEGIN PRIVATE KEY-----"}`,
		"no private key":         `{"type": "service_account", "client_email": "a@b"}`,
	} {
		if _, err := ParseServiceAccountKey([]byte(data)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := ParseServiceAccountKey([]byte(`{"type": "service_account", "client_email": "a@b", "private_key": "secret material"}`)); err == nil ||
		strings.Contains(err.Error(), "secret material") {
		t.Errorf("a broken key: %v, want an error without the key", err)
	}
}

func FuzzParseServiceAccountKey(f *testing.F) {
	f.Add([]byte(`{"type": "service_account", "client_email": "a@b", "private_key": "-----BEGIN PRIVATE KEY-----"}`))
	f.Add([]byte(`{"type": "external_account"}`))
	f.Add([]byte(`[]`))
	f.Fuzz(func(t *testing.T, data []byte) {
		key, err := ParseServiceAccountKey(data)
		if err == nil && (key.Type != "service_account" || key.ClientEmail == "") {
			t.Fatalf("accepted %q", data)
		}
	})
}

func TestAPIEndpoint(t *testing.T) {
	cases := []struct{ in, want string }{
		{"http://gcs-emulator:4443", "http://gcs-emulator:4443/storage/v1/"},
		{"http://gcs-emulator:4443/", "http://gcs-emulator:4443/storage/v1/"},
		{"https://storage-example.p.googleapis.com/storage/v1", "https://storage-example.p.googleapis.com/storage/v1/"},
	}
	for _, c := range cases {
		if got, err := APIEndpoint(c.in); err != nil || got != c.want {
			t.Errorf("APIEndpoint(%q) = %q, %v, want %q", c.in, got, err, c.want)
		}
	}
	for _, bad := range []string{"gcs-emulator:4443", "ftp://gcs", "https://gcs/?key=x", "https://user:pw@gcs"} {
		if _, err := APIEndpoint(bad); err == nil {
			t.Errorf("APIEndpoint(%q) succeeded", bad)
		}
	}
}

func TestNewRefusesABrokenConfiguration(t *testing.T) {
	ctx := context.Background()
	for name, cfg := range map[string]Config{
		"no bucket":             {},
		"a prefix that escapes": {Bucket: "kbo", Prefix: "../x"},
		"a broken endpoint":     {Bucket: "kbo", Endpoint: "gcs:4443"},
		"a chunk below 256 KiB": {Bucket: "kbo", ChunkSize: 64 << 10},
		"another credential":    {Bucket: "kbo", CredentialsJSON: []byte(`{"type": "external_account"}`)},
	} {
		if _, err := New(ctx, cfg); err == nil {
			t.Errorf("%s: New succeeded", name)
		}
	}
}

func TestWrapMapsServiceErrorsToStoreErrors(t *testing.T) {
	cases := []struct {
		name       string
		err        error
		bucketWide bool
		want       error
	}{
		{"a 404 of an object", &googleapi.Error{Code: 404, Message: "No such object"}, false, store.ErrNotFound},
		{"a 404 of a listing", &googleapi.Error{Code: 404, Message: "The specified bucket does not exist."}, true, store.ErrUnavailable},
		{"a 401", &googleapi.Error{Code: 401}, false, store.ErrUnauthorized},
		{"a 403", &googleapi.Error{Code: 403, Message: "does not have storage.objects.create access"}, true, store.ErrUnauthorized},
		{"throttling", &googleapi.Error{Code: 429}, false, store.ErrUnavailable},
		{"a 503", &googleapi.Error{Code: 503}, false, store.ErrUnavailable},
		{"a refused connection", &url.Error{Op: "Get", URL: "http://gcs:4443", Err: &net.OpError{Op: "dial", Err: errors.New("connection refused")}}, false, store.ErrUnavailable},
	}
	for _, tc := range cases {
		if got := wrap(fmt.Errorf("op: %w", tc.err), "kbo", tc.bucketWide); !errors.Is(got, tc.want) {
			t.Errorf("%s: wrap = %v, want %v", tc.name, got, tc.want)
		}
	}
	if wrap(nil, "kbo", false) != nil {
		t.Error("wrap(nil) is not nil")
	}
	if got := wrap(context.Canceled, "kbo", false); !errors.Is(got, context.Canceled) || errors.Is(got, store.ErrUnavailable) {
		t.Errorf("wrap(context.Canceled) = %v", got)
	}
	if got := wrap(&googleapi.Error{Code: 400}, "kbo", false); errors.Is(got, store.ErrNotFound) || errors.Is(got, store.ErrUnavailable) || errors.Is(got, store.ErrUnauthorized) {
		t.Errorf("wrap of a 400 = %v", got)
	}
}

func TestRetryableErrors(t *testing.T) {
	for _, err := range []error{
		&googleapi.Error{Code: 429}, &googleapi.Error{Code: 503}, &googleapi.Error{Code: 408},
		&url.Error{Op: "Get", URL: "http://gcs:4443", Err: &net.OpError{Op: "dial", Err: errors.New("connection refused")}},
		fmt.Errorf("read: %w", io.ErrUnexpectedEOF),
	} {
		if !retryable(err) {
			t.Errorf("%v is not retried", err)
		}
	}
	for _, err := range []error{
		&googleapi.Error{Code: 404}, &googleapi.Error{Code: 403}, &googleapi.Error{Code: 400},
		context.Canceled, fmt.Errorf("put: %w", context.DeadlineExceeded), errors.New("the source broke"),
	} {
		if retryable(err) {
			t.Errorf("%v is retried", err)
		}
	}
}

func TestRetryStopsAfterTheLastAttempt(t *testing.T) {
	calls := 0
	err := retry(context.Background(), func() error { calls++; return &googleapi.Error{Code: 400} })
	if calls != 1 || err == nil {
		t.Errorf("a request that cannot succeed was sent %d times (%v)", calls, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	calls = 0
	if err := retry(ctx, func() error { calls++; return &googleapi.Error{Code: 503} }); calls != 1 || err == nil {
		t.Errorf("after the context ended the request was sent %d times (%v)", calls, err)
	}
}

// tokenServer answers token requests like the token endpoint of a service
// account, or refuses them.
type tokenServer struct {
	*httptest.Server
	requests atomic.Int32
	refuse   atomic.Bool
}

func newTokenServer(t *testing.T) *tokenServer {
	ts := &tokenServer{}
	ts.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ts.requests.Add(1)
		if err := r.ParseForm(); err != nil || r.Form.Get("assertion") == "" {
			http.Error(w, `{"error": "invalid_request"}`, http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if ts.refuse.Load() {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"error": "invalid_grant", "error_description": "Invalid JWT Signature."}`)
			return
		}
		fmt.Fprint(w, `{"access_token": "test-token", "token_type": "Bearer", "expires_in": 3600}`)
	}))
	t.Cleanup(ts.Close)
	return ts
}

// emulator starts the storage emulator with the bucket "kbo" and returns
// its endpoint.
func emulator(t *testing.T) string {
	t.Helper()
	c := storetest.StartContainer(t, storetest.ContainerSpec{
		Name:  "fake-gcs",
		Image: storetest.FakeGCSImage,
		Port:  4443,
		// Resumable uploads continue at the URL the server hands out: the
		// address the tests reach it at.
		Args: []string{"-scheme", "http", "-port", "4443", "-backend", "memory",
			"-external-url", "http://127.0.0.1:{port}", "-public-host", "127.0.0.1:{port}"},
	})
	endpoint := "http://" + c.Address()
	admin, err := New(context.Background(), Config{Bucket: "kbo", Endpoint: endpoint})
	if err != nil {
		t.Fatal(err)
	}
	storetest.WaitFor(t, time.Minute, func() error {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := admin.service.Buckets.Insert("kbo-test", &raw.Bucket{Name: "kbo"}).Context(ctx).Do()
		return err
	})
	return endpoint
}

func open(t *testing.T, cfg Config) *Store {
	t.Helper()
	cfg.Prefix = storetest.RandomPrefix()
	s, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestEmulatorConformanceWithAServiceAccountKey(t *testing.T) {
	endpoint := emulator(t)
	tokens := newTokenServer(t)
	cfg := Config{Bucket: "kbo", Endpoint: endpoint, CredentialsJSON: serviceAccountKey(t, tokens.URL+"/token"), ChunkSize: 256 << 10}
	storetest.Run(t, func(t *testing.T) store.Store { return open(t, cfg) },
		// Several chunks of a resumable upload.
		storetest.Options{LargeSize: 3<<20 + 1})
	if tokens.requests.Load() == 0 {
		t.Error("the store never asked for a token: requests were not authenticated with the key")
	}
}

// Behind a gateway that limits its bandwidth, a resumable upload fills
// its chunks from a body that arrives a piece at a time, and a download
// is read at the limit's rate.
func TestEmulatorBehindALimitedGateway(t *testing.T) {
	cfg := Config{Bucket: "kbo", Endpoint: emulator(t), ChunkSize: 256 << 10}
	gatewaytest.CheckLimitedTransfers(t, open(t, cfg), gatewaytest.Options{})
}

func TestEmulatorConformanceEncrypted(t *testing.T) {
	cfg := Config{Bucket: "kbo", Endpoint: emulator(t), ChunkSize: 256 << 10}
	storetest.Run(t, func(t *testing.T) store.Store { return encrypted(t, open(t, cfg)) },
		storetest.Options{LargeSize: 1<<20 + 1, ListSizesStored: true})
}

func TestEmulatorAFailedResumableUploadLeavesNoObject(t *testing.T) {
	s := open(t, Config{Bucket: "kbo", Endpoint: emulator(t), ChunkSize: 256 << 10})
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	broken := errors.New("the source broke")
	if _, err := s.Put(ctx, "backups/b1/data.tar.zst.00000", &failAfter{remaining: 3<<20 + 10, err: broken}); !errors.Is(err, broken) {
		t.Fatalf("Put of a failing stream = %v, want the source's error", err)
	}
	if _, err := s.Stat(ctx, "backups/b1/data.tar.zst.00000"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("Stat after the failed upload = %v, want ErrNotFound", err)
	}
}

func TestEmulatorARefusedKeyIsUnauthorized(t *testing.T) {
	endpoint := emulator(t)
	tokens := newTokenServer(t)
	tokens.refuse.Store(true)
	s := open(t, Config{Bucket: "kbo", Endpoint: endpoint, CredentialsJSON: serviceAccountKey(t, tokens.URL+"/token")})
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := store.Probe(ctx, s, false); !errors.Is(err, store.ErrUnauthorized) {
		t.Fatalf("Probe with a refused key = %v, want ErrUnauthorized", err)
	}
}

func TestEmulatorAMissingBucketIsUnavailable(t *testing.T) {
	s := open(t, Config{Bucket: "no-such-bucket", Endpoint: emulator(t)})
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	err := store.Probe(ctx, s, false)
	if !errors.Is(err, store.ErrUnavailable) || !strings.Contains(err.Error(), "no-such-bucket") {
		t.Fatalf("Probe of a missing bucket = %v, want ErrUnavailable naming the bucket", err)
	}
	if err := store.Probe(ctx, s, true); !errors.Is(err, store.ErrUnavailable) {
		t.Fatalf("read-only Probe of a missing bucket = %v, want ErrUnavailable", err)
	}
}

func TestAnUnreachableServerIsUnavailable(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	s := open(t, Config{Bucket: "kbo", Endpoint: "http://" + addr})
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	if _, err := s.Stat(ctx, "backups/b1/kbo-backup.json"); !errors.Is(err, store.ErrUnavailable) {
		t.Fatalf("Stat on an unreachable server = %v, want ErrUnavailable", err)
	}
}

// failAfter delivers zeros and then fails.
type failAfter struct {
	remaining int
	err       error
}

func (r *failAfter) Read(p []byte) (int, error) {
	if r.remaining == 0 {
		return 0, r.err
	}
	n := min(len(p), r.remaining)
	clear(p[:n])
	r.remaining -= n
	return n, nil
}

// encrypted wraps a store in the encryption of the gateway.
func encrypted(t *testing.T, inner store.Store) store.Store {
	t.Helper()
	id, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	keys, err := crypt.ParseKeys(id.String(), "")
	if err != nil {
		t.Fatal(err)
	}
	s, err := crypt.New(inner, keys)
	if err != nil {
		t.Fatal(err)
	}
	return s
}
