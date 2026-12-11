package azure

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/container"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/sas"

	"filippo.io/age"

	"github.com/Shavell/kbo/internal/gateway/gatewaytest"
	"github.com/Shavell/kbo/internal/store"
	"github.com/Shavell/kbo/internal/store/crypt"
	"github.com/Shavell/kbo/internal/store/storetest"
)

// The account of the emulator: its well-known development key.
const (
	emulatorAccount = "devstoreaccount1"
	emulatorKey     = "Eby8vdM02xNOcqFlqUwJPLlmEtlCDXJ1OUzFT50uSRZ6IFsuFq2UVErCz4I6tq/K1SZFPTOtr/KBHBeksoGMGw=="
	testSAS         = "sv=2025-01-05&ss=b&srt=co&sp=rwdlac&se=2030-01-01T00:00:00Z&sig=c2lnbmF0dXJl"
)

func validConfig() Config {
	return Config{Account: "kbobackups", Container: "backups", AccountKey: emulatorKey}
}

func TestNewAcceptsAValidConfiguration(t *testing.T) {
	for name, change := range map[string]func(*Config){
		"a shared key":                  func(*Config) {},
		"a SAS token":                   func(c *Config) { c.AccountKey, c.SASToken = "", testSAS },
		"a SAS token with a question":   func(c *Config) { c.AccountKey, c.SASToken = "", "?"+testSAS },
		"another cloud":                 func(c *Config) { c.Endpoint = "https://kbobackups.blob.core.usgovcloudapi.net/" },
		"an emulator addressed by path": func(c *Config) { c.Endpoint = "http://127.0.0.1:10000/devstoreaccount1" },
		"a prefix":                      func(c *Config) { c.Prefix = "clusters/production" },
		"the smallest block size":       func(c *Config) { c.BlockSize = minBlockSize },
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
		"no account":                 func(c *Config) { c.Account = "" },
		"no container":               func(c *Config) { c.Container = "" },
		"no credentials":             func(c *Config) { c.AccountKey = "" },
		"both kinds of credentials":  func(c *Config) { c.SASToken = testSAS },
		"a key that is not base64":   func(c *Config) { c.AccountKey = "not base64!" },
		"a SAS token without sig":    func(c *Config) { c.AccountKey, c.SASToken = "", "sv=2025-01-05&sp=r" },
		"an endpoint without scheme": func(c *Config) { c.Endpoint = "kbobackups.blob.core.windows.net" },
		"an endpoint with a query":   func(c *Config) { c.Endpoint = "https://kbobackups.blob.core.windows.net/?sig=x" },
		"a prefix that escapes":      func(c *Config) { c.Prefix = "../other" },
		"a block size below 1 MiB":   func(c *Config) { c.BlockSize = 64 << 10 },
	} {
		cfg := validConfig()
		change(&cfg)
		if _, err := New(cfg); err == nil {
			t.Errorf("%s: New succeeded, want an error", name)
		}
	}
}

func TestErrorsOfTheConfigurationNeverShowTheCredentials(t *testing.T) {
	cfg := validConfig()
	cfg.AccountKey = "c2VjcmV0!"
	if _, err := New(cfg); err == nil || strings.Contains(err.Error(), "c2VjcmV0") {
		t.Errorf("New with a broken key = %v, want an error without the key", err)
	}
	cfg = validConfig()
	cfg.AccountKey, cfg.SASToken = "", "sp=r&secretpart=1"
	if _, err := New(cfg); err == nil || strings.Contains(err.Error(), "secretpart") {
		t.Errorf("New with a broken SAS token = %v, want an error without the token", err)
	}
}

func TestContainerURL(t *testing.T) {
	cases := []struct{ endpoint, want string }{
		{"", "https://kbobackups.blob.core.windows.net/backups"},
		{"https://kbobackups.blob.core.chinacloudapi.cn/", "https://kbobackups.blob.core.chinacloudapi.cn/backups"},
		{"http://blob-emulator:10000/kbobackups", "http://blob-emulator:10000/kbobackups/backups"},
	}
	for _, c := range cases {
		got, err := ContainerURL(c.endpoint, "kbobackups", "backups")
		if err != nil || got != c.want {
			t.Errorf("ContainerURL(%q) = %q, %v, want %q", c.endpoint, got, err, c.want)
		}
	}
}

func responseError(status int, code string) error {
	return &azcore.ResponseError{StatusCode: status, ErrorCode: code}
}

func TestWrapMapsServiceErrorsToStoreErrors(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want error
	}{
		{"a missing blob", responseError(404, "BlobNotFound"), store.ErrNotFound},
		{"a 404 without a code", responseError(404, ""), store.ErrNotFound},
		{"a missing container", responseError(404, "ContainerNotFound"), store.ErrUnavailable},
		{"a wrong key", responseError(403, "AuthenticationFailed"), store.ErrUnauthorized},
		{"a SAS without the permission", responseError(403, "AuthorizationPermissionMismatch"), store.ErrUnauthorized},
		{"a 403 without a code", responseError(403, ""), store.ErrUnauthorized},
		{"a busy server", responseError(503, "ServerBusy"), store.ErrUnavailable},
		{"throttling", responseError(429, ""), store.ErrUnavailable},
		{"a refused connection", &url.Error{Op: "Get", URL: "http://blob:10000/x", Err: &net.OpError{Op: "dial", Err: errors.New("connection refused")}}, store.ErrUnavailable},
		{"a name that does not resolve", &net.DNSError{Err: "no such host", Name: "kbobackups.blob.core.windows.net", IsNotFound: true}, store.ErrUnavailable},
	}
	for _, tc := range cases {
		if got := wrap(tc.err, "backups"); !errors.Is(got, tc.want) {
			t.Errorf("%s: wrap = %v, want %v", tc.name, got, tc.want)
		}
	}
	if got := wrap(responseError(404, "ContainerNotFound"), "backups"); !strings.Contains(got.Error(), `"backups"`) {
		t.Errorf("a missing container: %v does not name the container", got)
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
	bad := responseError(http.StatusBadRequest, "InvalidQueryParameterValue")
	for _, sentinel := range []error{store.ErrNotFound, store.ErrUnauthorized, store.ErrUnavailable} {
		if errors.Is(wrap(bad, "backups"), sentinel) {
			t.Errorf("wrap of a 400 = %v", sentinel)
		}
	}
}

func TestErrorsNeverCarryTheSASToken(t *testing.T) {
	err := &url.Error{Op: "Get", URL: "https://kbobackups.blob.core.windows.net/backups/x?sv=1&sig=supersecret",
		Err: &net.OpError{Op: "dial", Err: errors.New("connection refused")}}
	got := wrap(fmt.Errorf("download: %w", err), "backups")
	if strings.Contains(got.Error(), "supersecret") || !errors.Is(got, store.ErrUnavailable) {
		t.Fatalf("wrap = %q, want ErrUnavailable without the query", got)
	}
}

// emulator starts the blob service emulator and returns its endpoint.
func emulator(t *testing.T) string {
	t.Helper()
	c := storetest.StartContainer(t, storetest.ContainerSpec{
		Name:  "azurite",
		Image: storetest.AzuriteImage,
		Port:  10000,
		Args: []string{"azurite-blob", "--blobHost", "0.0.0.0", "--blobPort", "10000",
			"--inMemoryPersistence", "--skipApiVersionCheck", "--loose"},
	})
	endpoint := "http://" + c.Address() + "/" + emulatorAccount
	admin, err := New(Config{Account: emulatorAccount, Container: "kbo", Endpoint: endpoint, AccountKey: emulatorKey})
	if err != nil {
		t.Fatal(err)
	}
	storetest.WaitFor(t, time.Minute, func() error {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := admin.client.Create(ctx, nil)
		return err
	})
	return endpoint
}

// open returns a store on a prefix of its own.
func open(t *testing.T, cfg Config) *Store {
	t.Helper()
	cfg.Prefix = storetest.RandomPrefix()
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestEmulatorConformanceWithASharedKey(t *testing.T) {
	cfg := Config{Account: emulatorAccount, Container: "kbo", Endpoint: emulator(t), AccountKey: emulatorKey, BlockSize: minBlockSize}
	storetest.Run(t, func(t *testing.T) store.Store { return open(t, cfg) },
		// Several blocks, and more than the single-request size.
		storetest.Options{LargeSize: 3*minBlockSize + 1<<19})
}

// Behind a gateway that limits its bandwidth, the store reads uploads a
// piece at a time and serves downloads that the limit slows down. A
// download is read within the per-request try timeout of the Azure
// client; here it takes more than twice that long, so it must be resumed
// where it broke off (readRetries), as a download of a large chunk at a
// low limit is with the default timeout.
func TestEmulatorBehindALimitedGateway(t *testing.T) {
	cfg := Config{Account: emulatorAccount, Container: "kbo", Endpoint: emulator(t), AccountKey: emulatorKey,
		BlockSize: minBlockSize, tryTimeout: time.Second}
	took := gatewaytest.CheckLimitedTransfers(t, open(t, cfg), gatewaytest.Options{Rate: 1 << 20, Size: 5 << 19})
	if took < 2*cfg.tryTimeout {
		t.Fatalf("the download took %v: not long enough to outlast the try timeout of %v", took, cfg.tryTimeout)
	}
}

func TestEmulatorConformanceWithASASToken(t *testing.T) {
	endpoint := emulator(t)
	cred, err := container.NewSharedKeyCredential(emulatorAccount, emulatorKey)
	if err != nil {
		t.Fatal(err)
	}
	params, err := sas.BlobSignatureValues{
		Protocol:      sas.ProtocolHTTPSandHTTP,
		ExpiryTime:    time.Now().Add(time.Hour).UTC(),
		Permissions:   (&sas.ContainerPermissions{Read: true, Add: true, Create: true, Write: true, Delete: true, List: true}).String(),
		ContainerName: "kbo",
	}.SignWithSharedKey(cred)
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{Account: emulatorAccount, Container: "kbo", Endpoint: endpoint, SASToken: params.Encode(), BlockSize: minBlockSize}
	storetest.Run(t, func(t *testing.T) store.Store { return open(t, cfg) },
		storetest.Options{LargeSize: 2*minBlockSize + 1})
}

func TestEmulatorConformanceEncrypted(t *testing.T) {
	cfg := Config{Account: emulatorAccount, Container: "kbo", Endpoint: emulator(t), AccountKey: emulatorKey, BlockSize: minBlockSize}
	storetest.Run(t, func(t *testing.T) store.Store { return encrypted(t, open(t, cfg)) },
		storetest.Options{LargeSize: 2*minBlockSize + 1, ListSizesStored: true})
}

func TestEmulatorAFailedUploadOfSeveralBlocksLeavesNoBlob(t *testing.T) {
	s := open(t, Config{Account: emulatorAccount, Container: "kbo", Endpoint: emulator(t), AccountKey: emulatorKey, BlockSize: minBlockSize})
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	broken := errors.New("the source broke")
	if _, err := s.Put(ctx, "backups/b1/data.tar.zst.00000", &failAfter{remaining: 3*minBlockSize + 10, err: broken}); !errors.Is(err, broken) {
		t.Fatalf("Put of a failing stream = %v, want the source's error", err)
	}
	if _, err := s.Stat(ctx, "backups/b1/data.tar.zst.00000"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("Stat after the failed upload = %v, want ErrNotFound", err)
	}
	listing, err := s.List(ctx, "backups/b1")
	if err != nil || len(listing.Objects) != 0 {
		t.Fatalf("List after the failed upload = %+v, %v, want nothing", listing, err)
	}
}

func TestEmulatorWrongCredentialsAreUnauthorized(t *testing.T) {
	endpoint := emulator(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	s, err := New(Config{Account: emulatorAccount, Container: "kbo", Endpoint: endpoint, AccountKey: "bm90IHRoZSBrZXk="})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Probe(ctx, s, false); !errors.Is(err, store.ErrUnauthorized) {
		t.Fatalf("Probe with a wrong key = %v, want ErrUnauthorized", err)
	}
}

func TestEmulatorAMissingContainerIsUnavailable(t *testing.T) {
	endpoint := emulator(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	s, err := New(Config{Account: emulatorAccount, Container: "no-such-container", Endpoint: endpoint, AccountKey: emulatorKey})
	if err != nil {
		t.Fatal(err)
	}
	err = store.Probe(ctx, s, false)
	if !errors.Is(err, store.ErrUnavailable) || !strings.Contains(err.Error(), "no-such-container") {
		t.Fatalf("Probe of a missing container = %v, want ErrUnavailable naming the container", err)
	}
	if err := store.Probe(ctx, s, true); !errors.Is(err, store.ErrUnavailable) {
		t.Fatalf("read-only Probe of a missing container = %v, want ErrUnavailable", err)
	}
}

func TestAnUnreachableServiceIsUnavailable(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	cfg := validConfig()
	cfg.Endpoint = "http://" + addr + "/kbobackups"
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := s.Stat(ctx, "backups/b1/kbo-backup.json"); !errors.Is(err, store.ErrUnavailable) {
		t.Fatalf("Stat on an unreachable service = %v, want ErrUnavailable", err)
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

var _ io.Reader = (*failAfter)(nil)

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
