package s3

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"

	"github.com/Shavell/kbo/internal/store"
	"github.com/Shavell/kbo/internal/store/storetest"
)

func validConfig() Config {
	return Config{Endpoint: "https://s3.example.com", Bucket: "backups", AccessKeyID: "id", SecretAccessKey: "secret"}
}

func TestNewAcceptsAValidConfiguration(t *testing.T) {
	for name, change := range map[string]func(*Config){
		"minimal":                  func(*Config) {},
		"plain http with a port":   func(c *Config) { c.Endpoint = "http://objects.storage.svc:9000" },
		"a trailing slash":         func(c *Config) { c.Endpoint = "https://s3.example.com/" },
		"a prefix":                 func(c *Config) { c.Prefix = "clusters/production" },
		"path addressing":          func(c *Config) { c.AddressingStyle = AddressingPath },
		"virtual-hosted":           func(c *Config) { c.AddressingStyle = AddressingVirtualHosted },
		"a session token":          func(c *Config) { c.SessionToken = "token" },
		"the smallest part size":   func(c *Config) { c.PartSize = minPartSize },
		"certificate checking off": func(c *Config) { c.InsecureSkipTLSVerify = true },
	} {
		cfg := validConfig()
		change(&cfg)
		if _, err := New(cfg); err != nil {
			t.Errorf("%s: New = %v, want nil", name, err)
		}
	}
}

func TestNewRefusesABrokenConfiguration(t *testing.T) {
	for name, change := range map[string]func(*Config){
		"no endpoint":                func(c *Config) { c.Endpoint = "" },
		"an endpoint without scheme": func(c *Config) { c.Endpoint = "s3.example.com" },
		"another scheme":             func(c *Config) { c.Endpoint = "ftp://s3.example.com" },
		"an endpoint with a path":    func(c *Config) { c.Endpoint = "https://s3.example.com/bucket" },
		"no bucket":                  func(c *Config) { c.Bucket = "" },
		"no access key":              func(c *Config) { c.AccessKeyID = "" },
		"no secret key":              func(c *Config) { c.SecretAccessKey = "" },
		"a prefix that escapes":      func(c *Config) { c.Prefix = "../other" },
		"a prefix with a slash":      func(c *Config) { c.Prefix = "clusters/" },
		"an unknown addressing":      func(c *Config) { c.AddressingStyle = "dns" },
		"a part size below 5 MiB":    func(c *Config) { c.PartSize = 1 << 20 },
		"a CA bundle without PEM":    func(c *Config) { c.CABundle = []byte("not a certificate") },
	} {
		cfg := validConfig()
		change(&cfg)
		if _, err := New(cfg); err == nil {
			t.Errorf("%s: New succeeded, want an error", name)
		}
	}
}

func TestWrapMapsClientErrorsToStoreErrors(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want error
	}{
		{"a missing key", minio.ErrorResponse{Code: "NoSuchKey", StatusCode: 404}, store.ErrNotFound},
		{"a 404 without a code, as HEAD answers", minio.ErrorResponse{StatusCode: 404}, store.ErrNotFound},
		{"a missing bucket", minio.ErrorResponse{Code: "NoSuchBucket", BucketName: "backups", StatusCode: 404}, store.ErrUnavailable},
		{"access denied", minio.ErrorResponse{Code: "AccessDenied", StatusCode: 403}, store.ErrUnauthorized},
		{"an unknown access key", minio.ErrorResponse{Code: "InvalidAccessKeyId", StatusCode: 403}, store.ErrUnauthorized},
		{"a wrong secret key", minio.ErrorResponse{Code: "SignatureDoesNotMatch", StatusCode: 403}, store.ErrUnauthorized},
		{"a 403 without a code", minio.ErrorResponse{StatusCode: 403}, store.ErrUnauthorized},
		{"the server asks to slow down", minio.ErrorResponse{Code: "SlowDown", StatusCode: 503}, store.ErrUnavailable},
		{"a refused connection", &url.Error{Op: "Put", URL: "http://s3:9000", Err: &net.OpError{Op: "dial", Err: errors.New("connection refused")}}, store.ErrUnavailable},
		{"a name that does not resolve", &net.DNSError{Err: "no such host", Name: "s3.example.com", IsNotFound: true}, store.ErrUnavailable},
	}
	for _, tc := range cases {
		if got := wrap(tc.err, "backups"); !errors.Is(got, tc.want) {
			t.Errorf("%s: wrap = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestWrapLeavesOtherErrorsAlone(t *testing.T) {
	if wrap(nil, "backups") != nil {
		t.Error("wrap(nil) is not nil")
	}
	for _, err := range []error{context.Canceled, context.DeadlineExceeded} {
		if got := wrap(fmt.Errorf("put: %w", err), "backups"); !errors.Is(got, err) || errors.Is(got, store.ErrUnavailable) {
			t.Errorf("wrap(%v) = %v, want the context's error and not ErrUnavailable", err, got)
		}
	}
	plain := errors.New("the source stream failed")
	if got := wrap(plain, "backups"); !errors.Is(got, plain) {
		t.Errorf("wrap of an unrelated error = %v, want it unchanged", got)
	}
	bad := minio.ErrorResponse{Code: "InvalidArgument", StatusCode: http.StatusBadRequest}
	for _, sentinel := range []error{store.ErrNotFound, store.ErrUnauthorized, store.ErrUnavailable} {
		if errors.Is(wrap(bad, "backups"), sentinel) {
			t.Errorf("wrap of a 400 = %v", sentinel)
		}
	}
}

// integrationConfig returns the configuration of the S3 server the
// integration tests run against, from the environment:
//
//	KBO_TEST_S3_ENDPOINT    for example http://127.0.0.1:9000 (required)
//	KBO_TEST_S3_ACCESS_KEY  KBO_TEST_S3_SECRET_KEY
//	KBO_TEST_S3_BUCKET      default "kbo-test"; created when missing
//	KBO_TEST_S3_REGION      default us-east-1
func integrationConfig(t *testing.T) Config {
	t.Helper()
	endpoint := os.Getenv("KBO_TEST_S3_ENDPOINT")
	if endpoint == "" {
		t.Skip("KBO_TEST_S3_ENDPOINT is not set: no S3 server to test against")
	}
	cfg := Config{
		Endpoint:        endpoint,
		Bucket:          os.Getenv("KBO_TEST_S3_BUCKET"),
		Region:          os.Getenv("KBO_TEST_S3_REGION"),
		AccessKeyID:     os.Getenv("KBO_TEST_S3_ACCESS_KEY"),
		SecretAccessKey: os.Getenv("KBO_TEST_S3_SECRET_KEY"),
		PartSize:        minPartSize,
	}
	if cfg.Bucket == "" {
		cfg.Bucket = "kbo-test"
	}
	return cfg
}

// openIntegration returns a store on a prefix of its own in the test
// bucket and removes the prefix when the test ends.
func openIntegration(t *testing.T, cfg Config) *Store {
	t.Helper()
	var nonce [6]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		t.Fatal(err)
	}
	cfg.Prefix = "test-" + hex.EncodeToString(nonce[:])
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	exists, err := s.client.BucketExists(ctx, cfg.Bucket)
	if err != nil {
		t.Fatalf("bucket %s: %v", cfg.Bucket, err)
	}
	if !exists {
		if err := s.client.MakeBucket(ctx, cfg.Bucket, minio.MakeBucketOptions{Region: cfg.Region}); err != nil {
			t.Fatalf("create bucket %s: %v", cfg.Bucket, err)
		}
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		// Everything below the store's own prefix: one level up from its keys.
		root, err := New(Config{Endpoint: cfg.Endpoint, Bucket: cfg.Bucket, Region: cfg.Region,
			AccessKeyID: cfg.AccessKeyID, SecretAccessKey: cfg.SecretAccessKey})
		if err == nil {
			_, _ = root.DeletePrefix(ctx, cfg.Prefix)
		}
	})
	return s
}

func TestIntegrationConformance(t *testing.T) {
	cfg := integrationConfig(t)
	storetest.Run(t, func(t *testing.T) store.Store { return openIntegration(t, cfg) },
		// Larger than two parts and than the single-request size.
		storetest.Options{LargeSize: 2*minPartSize + 1<<20})
}

func TestIntegrationAnAbortedUploadLeavesNoPendingUpload(t *testing.T) {
	cfg := integrationConfig(t)
	s := openIntegration(t, cfg)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	broken := errors.New("the source broke")
	src := &failAfter{remaining: 2*minPartSize + 1, err: broken}
	if _, err := s.Put(ctx, "backups/b1/data.tar.zst.00000", src); err == nil {
		t.Fatal("Put of a failing stream succeeded")
	}
	for upload := range s.client.ListIncompleteUploads(ctx, cfg.Bucket, s.object("backups"), true) {
		if upload.Err != nil {
			t.Skipf("the server cannot list incomplete uploads: %v", upload.Err)
		}
		t.Errorf("a pending multipart upload is left behind: %s", upload.Key)
	}
}

func TestIntegrationWrongCredentialsAreUnauthorized(t *testing.T) {
	cfg := integrationConfig(t)
	cfg.SecretAccessKey = "not-the-secret-key"
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := store.Probe(ctx, s, false); !errors.Is(err, store.ErrUnauthorized) {
		t.Fatalf("Probe with a wrong secret key = %v, want ErrUnauthorized", err)
	}
}

func TestIntegrationAMissingBucketIsUnavailable(t *testing.T) {
	cfg := integrationConfig(t)
	cfg.Bucket = "kbo-test-no-such-bucket"
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	err = store.Probe(ctx, s, false)
	if !errors.Is(err, store.ErrUnavailable) || !strings.Contains(err.Error(), cfg.Bucket) {
		t.Fatalf("Probe of a missing bucket = %v, want ErrUnavailable naming the bucket", err)
	}
}

func TestAnUnreachableServerIsUnavailable(t *testing.T) {
	// A port nothing listens on: reserved, then released.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()

	cfg := validConfig()
	cfg.Endpoint = "http://" + addr
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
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
