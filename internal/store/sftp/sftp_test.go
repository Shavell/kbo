package sftp

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"filippo.io/age"

	"github.com/Shavell/kbo/internal/gateway/gatewaytest"
	"github.com/Shavell/kbo/internal/store"
	"github.com/Shavell/kbo/internal/store/crypt"
	"github.com/Shavell/kbo/internal/store/storetest"
)

// keyPair returns a new ed25519 key as a private key file and a public key.
func keyPair(t testing.TB) ([]byte, ssh.PublicKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	public, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(block), public
}

func validConfig(t *testing.T) Config {
	_, hostKey := keyPair(t)
	return Config{Host: "files.example.com", Path: "/upload", User: "kbo", Password: "secret", KnownHosts: authorized(hostKey)}
}

func TestNewAcceptsAValidConfiguration(t *testing.T) {
	privateKey, hostKey := keyPair(t)
	for name, change := range map[string]func(*Config){
		"a password":              func(*Config) {},
		"a private key":           func(c *Config) { c.Password, c.PrivateKey = "", privateKey },
		"both":                    func(c *Config) { c.PrivateKey = privateKey },
		"a relative path":         func(c *Config) { c.Path = "backups" },
		"another port":            func(c *Config) { c.Port, c.KnownHosts = 2222, "[files.example.com]:2222 "+authorized(hostKey) },
		"a known_hosts line":      func(c *Config) { c.KnownHosts = "files.example.com " + authorized(hostKey) },
		"a prefix":                func(c *Config) { c.Prefix = "clusters/production" },
		"an IPv6 address":         func(c *Config) { c.Host = "2001:db8::1" },
		"a certificate authority": func(c *Config) { c.KnownHosts = "@cert-authority *.example.com " + authorized(hostKey) },
	} {
		cfg := validConfig(t)
		change(&cfg)
		if _, err := New(cfg); err != nil {
			t.Errorf("%s: New = %v, want nil", name, err)
		}
	}
}

func TestNewRefusesABrokenConfiguration(t *testing.T) {
	_, hostKey := keyPair(t)
	encrypted, err := ssh.MarshalPrivateKeyWithPassphrase(ed25519.NewKeyFromSeed(make([]byte, 32)), "", []byte("passphrase"))
	if err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*Config){
		"no host":                       func(c *Config) { c.Host = "" },
		"no path":                       func(c *Config) { c.Path = "" },
		"no user":                       func(c *Config) { c.User = "" },
		"no credentials":                func(c *Config) { c.Password = "" },
		"a port out of range":           func(c *Config) { c.Port = 70000 },
		"no known hosts":                func(c *Config) { c.KnownHosts = "" },
		"known hosts of another server": func(c *Config) { c.KnownHosts = "other.example.com " + authorized(hostKey) },
		"known hosts of another port":   func(c *Config) { c.Port = 2222; c.KnownHosts = "files.example.com " + authorized(hostKey) },
		"a key that is not one":         func(c *Config) { c.PrivateKey = []byte("not a key") },
		"a key with a passphrase":       func(c *Config) { c.PrivateKey = pem.EncodeToMemory(encrypted) },
		"a prefix that escapes":         func(c *Config) { c.Prefix = "../other" },
	} {
		cfg := validConfig(t)
		change(&cfg)
		if _, err := New(cfg); err == nil {
			t.Errorf("%s: New succeeded, want an error", name)
		}
	}
}

func TestUnder(t *testing.T) {
	for _, c := range []struct {
		dir, top string
		want     bool
	}{
		{"/upload/a", "/upload", true},
		{"/upload", "/upload", false},
		{"/uploads", "/upload", false},
		{"/a", "/", true},
		{"a/b", ".", true},
		{".", ".", false},
		{"/a", ".", false},
		{"backups/x", "backups", true},
		{"backups", "backups", false},
	} {
		if got := under(c.dir, c.top); got != c.want {
			t.Errorf("under(%q, %q) = %v, want %v", c.dir, c.top, got, c.want)
		}
	}
}

// server is an SFTP server in a container: the user "kbo" with the
// password "secret" and a key, chrooted to its home with the writable
// directory "/upload".
type server struct {
	host, port string
	privateKey []byte
	hostKey    ssh.PublicKey
	container  *storetest.Container
}

func startServer(t *testing.T) *server {
	t.Helper()
	hostPrivate, hostKey := keyPair(t)
	userPrivate, userKey := keyPair(t)
	c := storetest.StartContainer(t, storetest.ContainerSpec{
		Name:  "sftp",
		Image: storetest.SFTPImage,
		Port:  22,
		// The server's own start, after giving /home back to root.
		Entrypoint: "sh",
		Args:       []string{"-c", storetest.SFTPStart, "sh", "kbo:secret:1001:100:upload"},
		Files: map[string][]byte{
			"/etc/ssh/ssh_host_ed25519_key":   hostPrivate,
			"/home/kbo/.ssh/keys/kbo-key.pub": ssh.MarshalAuthorizedKey(userKey),
		},
	})
	host, port, _ := net.SplitHostPort(c.Address())
	storetest.WaitFor(t, time.Minute, func() error {
		conn, err := net.DialTimeout("tcp", c.Address(), 2*time.Second)
		if err != nil {
			return err
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
		banner, err := bufio.NewReader(conn).ReadString('\n')
		if err != nil || !strings.HasPrefix(banner, "SSH-2.0-") {
			return errors.New("no SSH banner yet")
		}
		return nil
	})
	return &server{host: host, port: port, privateKey: userPrivate, hostKey: hostKey, container: c}
}

func (s *server) config() Config {
	port, _ := strconv.Atoi(s.port)
	return Config{
		Host: s.host, Port: port, Path: "/upload", User: "kbo", Password: "secret",
		KnownHosts: "[" + s.host + "]:" + s.port + " " + authorized(s.hostKey),
	}
}

func open(t *testing.T, cfg Config) *Store {
	t.Helper()
	cfg.Prefix = storetest.RandomPrefix()
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestServerConformanceWithAPassword(t *testing.T) {
	srv := startServer(t)
	storetest.Run(t, func(t *testing.T) store.Store { return open(t, srv.config()) },
		storetest.Options{LargeSize: 3*copyBufferSize + 12345})
}

func TestServerConformanceWithAKey(t *testing.T) {
	srv := startServer(t)
	cfg := srv.config()
	cfg.Password, cfg.PrivateKey = "", srv.privateKey
	// A bare key pins the host whatever its name.
	cfg.KnownHosts = authorized(srv.hostKey)
	storetest.Run(t, func(t *testing.T) store.Store { return open(t, cfg) }, storetest.Options{})
}

// Behind a gateway that limits its bandwidth, an upload fills the
// store's writes from a body that arrives a piece at a time, and a
// download is read at the limit's rate.
func TestServerBehindALimitedGateway(t *testing.T) {
	srv := startServer(t)
	gatewaytest.CheckLimitedTransfers(t, open(t, srv.config()), gatewaytest.Options{})
}

func TestServerConformanceEncrypted(t *testing.T) {
	srv := startServer(t)
	storetest.Run(t, func(t *testing.T) store.Store { return encrypted(t, open(t, srv.config())) },
		storetest.Options{ListSizesStored: true})
}

func TestServerAFailedPutLeavesNoTemporaryFile(t *testing.T) {
	srv := startServer(t)
	s := open(t, srv.config())
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	broken := errors.New("the source broke")
	src := &failAfter{remaining: 2*copyBufferSize + 10, err: broken}
	if _, err := s.Put(ctx, "backups/b1/data.tar.zst.00000", src); !errors.Is(err, broken) {
		t.Fatalf("Put of a failing stream = %v, want the source's error", err)
	}
	c, err := s.client(ctx)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := c.sftp.ReadDir(s.file("backups/b1"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		t.Errorf("a failed Put left %s behind", e.Name())
	}
}

func TestServerSweepTemporaryRemovesOnlyOldFiles(t *testing.T) {
	srv := startServer(t)
	s := open(t, srv.config())
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if _, err := s.Put(ctx, "backups/b1/kbo-backup.json", bytes.NewReader([]byte("{}"))); err != nil {
		t.Fatal(err)
	}
	c, err := s.client(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for name, age := range map[string]time.Duration{"old": 48 * time.Hour, "fresh": time.Minute} {
		p := s.file("backups/b1/chunk." + name + tempMarker + "0123456789abcdef" + tempSuffix)
		f, err := c.sftp.Create(p)
		if err != nil {
			t.Fatal(err)
		}
		f.Close()
		when := time.Now().Add(-age)
		if err := c.sftp.Chtimes(p, when, when); err != nil {
			t.Fatal(err)
		}
	}
	n, err := s.SweepTemporary(ctx, 24*time.Hour)
	if err != nil || n != 1 {
		t.Fatalf("SweepTemporary = %d, %v, want 1, nil", n, err)
	}
	entries, err := c.sftp.ReadDir(s.file("backups/b1"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if len(names) != 2 || !strings.Contains(strings.Join(names, " "), "fresh") {
		t.Fatalf("after the sweep the directory holds %v, want the object and the fresh file", names)
	}
}

func TestServerABrokenConnectionIsReplaced(t *testing.T) {
	srv := startServer(t)
	s := open(t, srv.config())
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if _, err := s.Put(ctx, "a/b", bytes.NewReader([]byte("x"))); err != nil {
		t.Fatal(err)
	}
	c, err := s.client(ctx)
	if err != nil {
		t.Fatal(err)
	}
	c.close()
	if _, err := s.Stat(ctx, "a/b"); err != nil {
		t.Fatalf("Stat after the connection broke = %v, want a new connection", err)
	}
	if _, err := s.Put(ctx, "a/c", bytes.NewReader([]byte("y"))); err != nil {
		t.Fatalf("Put after the connection broke = %v", err)
	}
	// A connection that dies under the store, as when the server drops it.
	if c, err = s.client(ctx); err != nil {
		t.Fatal(err)
	}
	_ = c.ssh.Close()
	if _, err := s.Put(ctx, "a/d", bytes.NewReader([]byte("z"))); err != nil {
		t.Fatalf("Put on a connection the server dropped = %v", err)
	}
}

func TestServerAWrongPasswordIsUnauthorized(t *testing.T) {
	srv := startServer(t)
	cfg := srv.config()
	cfg.Password = "not-the-password"
	s := open(t, cfg)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	err := store.Probe(ctx, s, false)
	if !errors.Is(err, store.ErrUnauthorized) || strings.Contains(err.Error(), "not-the-password") {
		t.Fatalf("Probe with a wrong password = %v, want ErrUnauthorized without the password", err)
	}
}

func TestServerAnotherHostKeyIsRefused(t *testing.T) {
	srv := startServer(t)
	_, other := keyPair(t)
	cfg := srv.config()
	cfg.KnownHosts = authorized(other)
	s := open(t, cfg)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	err := store.Probe(ctx, s, true)
	if !errors.Is(err, store.ErrUnauthorized) || !strings.Contains(err.Error(), "not in knownHosts") {
		t.Fatalf("Probe of a server with another host key = %v, want ErrUnauthorized naming knownHosts", err)
	}
}

func TestServerAMissingDirectoryIsUnavailable(t *testing.T) {
	srv := startServer(t)
	cfg := srv.config()
	cfg.Path = "/no-such-directory"
	s := open(t, cfg)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	err := store.Probe(ctx, s, false)
	if !errors.Is(err, store.ErrUnavailable) || !strings.Contains(err.Error(), "/no-such-directory") {
		t.Fatalf("Probe of a missing directory = %v, want ErrUnavailable naming it", err)
	}
}

func TestAnUnreachableServerIsUnavailable(t *testing.T) {
	_, portText, _ := net.SplitHostPort(storetest.UnreachableAddress(t))
	port, _ := strconv.Atoi(portText)
	_, hostKey := keyPair(t)
	s, err := New(Config{Host: "127.0.0.1", Port: port, Path: "/upload", User: "kbo", Password: "secret", KnownHosts: authorized(hostKey)})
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

// A request on a connection the server dropped fails with the transport's
// EOF a moment before the connection's end is noticed.
func TestLost(t *testing.T) {
	defer func(w time.Duration) { lostWait = w }(lostWait)
	lostWait = 200 * time.Millisecond
	transportEOF := fmt.Errorf("failed to send packet: %w", io.EOF)
	for _, tc := range []struct {
		name string
		err  error
		ends bool // the connection ends 20 ms after the request failed
		want bool
	}{
		{"no error", nil, false, false},
		{"an error of the server", os.ErrPermission, true, false},
		{"the transport's EOF, then the connection ends", transportEOF, true, true},
		{"an unexpected EOF, then the connection ends", io.ErrUnexpectedEOF, true, true},
		{"an EOF on a connection that stays", transportEOF, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &conn{done: make(chan struct{})}
			if tc.ends {
				time.AfterFunc(20*time.Millisecond, func() { close(c.done) })
			}
			if got := c.lost(tc.err); got != tc.want {
				t.Errorf("lost(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}
