package etcd

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	pb "go.etcd.io/etcd/api/v3/etcdserverpb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
	"github.com/Shavell/kbo/internal/artifact"
	"github.com/Shavell/kbo/internal/layout"
	"github.com/Shavell/kbo/internal/store"
	"github.com/Shavell/kbo/internal/store/fs"
)

func TestMain(m *testing.M) {
	// Unreachable members are part of several tests; do not wait the
	// production timeout for each of them.
	statusTimeout = 2 * time.Second
	os.Exit(m.Run())
}

// member is a stand-in for an etcd member: it serves the two maintenance
// calls a snapshot needs, with TLS and a required client certificate.
type member struct {
	pb.UnimplementedMaintenanceServer
	// stream is what Snapshot sends; breakAfter > 0 ends it with an error
	// after that many bytes.
	stream     []byte
	breakAfter int
	learner    bool
	statusErr  error
}

func (m *member) Status(context.Context, *pb.StatusRequest) (*pb.StatusResponse, error) {
	if m.statusErr != nil {
		return nil, m.statusErr
	}
	return &pb.StatusResponse{
		Header:    &pb.ResponseHeader{Revision: 4242},
		Version:   "3.6.7",
		DbSize:    int64(len(m.stream)),
		IsLearner: m.learner,
	}, nil
}

func (m *member) Snapshot(_ *pb.SnapshotRequest, srv pb.Maintenance_SnapshotServer) error {
	const piece = 1000 // not a divisor of the block size: pieces straddle the trailer
	sent := 0
	for rest := m.stream; len(rest) > 0; {
		n := min(len(rest), piece)
		if m.breakAfter > 0 && sent+n > m.breakAfter {
			return status.Error(codes.Unavailable, "the member is shutting down")
		}
		if err := srv.Send(&pb.SnapshotResponse{Blob: rest[:n], RemainingBytes: uint64(len(rest) - n), Version: "3.6.0"}); err != nil {
			return err
		}
		sent += n
		rest = rest[n:]
	}
	return nil
}

// snapshotStream returns what a member sends for a database of the given
// number of blocks: the database followed by its SHA-256.
func snapshotStream(blocks int) []byte {
	db := make([]byte, blocks*blockSize)
	if _, err := rand.Read(db); err != nil {
		panic(err)
	}
	sum := sha256.Sum256(db)
	return append(db, sum[:]...)
}

// pki is a certificate authority with a server and a client certificate,
// written to files as an etcd deployment has them.
type pki struct {
	caFile, certFile, keyFile string
	serverTLS                 *tls.Config
}

func newPKI(t *testing.T) *pki {
	t.Helper()
	dir := t.TempDir()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "etcd-ca"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, _ := x509.ParseCertificate(caDER)
	issue := func(serial int64, name string, usage x509.ExtKeyUsage) (certPEM, keyPEM []byte) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		template := &x509.Certificate{
			SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: name},
			NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
			KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{usage},
			IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		}
		der, err := x509.CreateCertificate(rand.Reader, template, caCert, &key.PublicKey, caKey)
		if err != nil {
			t.Fatal(err)
		}
		keyDER, err := x509.MarshalECPrivateKey(key)
		if err != nil {
			t.Fatal(err)
		}
		return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
			pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	}
	write := func(name string, data []byte) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	serverCert, serverKey := issue(2, "etcd-server", x509.ExtKeyUsageServerAuth)
	clientCert, clientKey := issue(3, "etcd-client", x509.ExtKeyUsageClientAuth)
	pair, err := tls.X509KeyPair(serverCert, serverKey)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(caCert)
	return &pki{
		caFile:   write("ca.crt", caPEM),
		certFile: write("client.crt", clientCert),
		keyFile:  write("client.key", clientKey),
		serverTLS: &tls.Config{
			Certificates: []tls.Certificate{pair},
			ClientCAs:    pool,
			ClientAuth:   tls.RequireAndVerifyClientCert,
			MinVersion:   tls.VersionTLS12,
		},
	}
}

// serve starts the member and returns its endpoint.
func (p *pki) serve(t *testing.T, m *member) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer(grpc.Creds(credentials.NewTLS(p.serverTLS)))
	pb.RegisterMaintenanceServer(srv, m)
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(srv.Stop)
	return "https://" + l.Addr().String()
}

func (p *pki) source(endpoints ...string) *Source {
	return &Source{Endpoints: endpoints, CACert: p.caFile, Cert: p.certFile, Key: p.keyFile}
}

func newStore(t *testing.T) store.Store {
	t.Helper()
	s, err := fs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

var prefix = layout.EtcdPrefix("b1")

func testContext(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	return ctx
}

func wantNoArtifact(t *testing.T, s store.Store) {
	t.Helper()
	if _, err := s.Stat(context.Background(), layout.DescriptorKey(prefix)); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a failed snapshot left a descriptor behind (%v)", err)
	}
}

func TestEtcdSnapshotIsStoredAsTheMemberSentIt(t *testing.T) {
	p := newPKI(t)
	stream := snapshotStream(40)
	endpoint := p.serve(t, &member{stream: stream})
	s := newStore(t)

	result, err := Backup(testContext(t), s, prefix, Options{
		Etcd: p.source(endpoint), Distribution: "K3s", Node: "server-0", Version: "0.1.0",
		Artifact: artifact.Options{ChunkSize: artifact.MinChunkSize},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !result.OK || result.Skipped || result.Datastore != "Etcd" || result.Version != "3.6.7" || result.Node != "server-0" || result.Bytes != int64(len(stream)) {
		t.Fatalf("result = %+v", result)
	}
	descriptor, r, err := artifact.Open(testContext(t), s, prefix)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	stored, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(stored, stream) {
		t.Fatalf("the stored snapshot (%d bytes) is not the stream the member sent (%d bytes): a restore needs the trailer too", len(stored), len(stream))
	}
	want := layout.EtcdDetails{Datastore: kbov1.DatastoreEtcd, Version: "3.6.7", Node: "server-0", Endpoint: endpoint, Revision: 4242, Distribution: "K3s"}
	if descriptor.Kind != layout.KindEtcd || descriptor.Encoding != layout.EncodingZstd || descriptor.Etcd == nil || *descriptor.Etcd != want {
		t.Fatalf("descriptor = %+v, etcd details %+v, want %+v", descriptor, descriptor.Etcd, want)
	}
	if !strings.HasPrefix(descriptor.Chunks[0].Name, layout.EtcdSnapshotName+".") {
		t.Fatalf("the chunks are called %q, want %s.<n>", descriptor.Chunks[0].Name, layout.EtcdSnapshotName)
	}
}

func TestEtcdSnapshotWithAWrongTrailerIsRefused(t *testing.T) {
	p := newPKI(t)
	stream := snapshotStream(8)
	stream[100] ^= 0xff // the database changed on the way, the trailer did not
	s := newStore(t)
	_, err := Backup(testContext(t), s, prefix, Options{Etcd: p.source(p.serve(t, &member{stream: stream}))})
	if err == nil || !strings.Contains(err.Error(), "checksum trailer") {
		t.Fatalf("Backup = %v, want a checksum error", err)
	}
	wantNoArtifact(t, s)
}

func TestEtcdSnapshotWithoutATrailerIsRefused(t *testing.T) {
	p := newPKI(t)
	for name, stream := range map[string][]byte{
		"whole blocks only":      make([]byte, 8*blockSize),
		"a cut-off stream":       snapshotStream(8)[:5*blockSize+100],
		"nothing but a trailer":  snapshotStream(0),
		"an empty stream":        nil,
		"shorter than a trailer": make([]byte, 10),
	} {
		t.Run(name, func(t *testing.T) {
			s := newStore(t)
			_, err := Backup(testContext(t), s, prefix, Options{Etcd: p.source(p.serve(t, &member{stream: stream}))})
			if err == nil {
				t.Fatal("Backup accepted a stream that is not a complete snapshot")
			}
			wantNoArtifact(t, s)
		})
	}
}

func TestEtcdSnapshotThatBreaksOffIsNotStored(t *testing.T) {
	p := newPKI(t)
	s := newStore(t)
	_, err := Backup(testContext(t), s, prefix, Options{
		Etcd: p.source(p.serve(t, &member{stream: snapshotStream(64), breakAfter: 20_000})),
	})
	if err == nil || !strings.Contains(err.Error(), "shutting down") {
		t.Fatalf("Backup = %v, want the member's error", err)
	}
	wantNoArtifact(t, s)
}

// Every snapshot holds the agent pod that takes it, running. After the
// cluster's datastore was restored from the snapshot, the kubelet finds
// that pod again and the Job runs the agent once more: its new snapshot
// must not replace the one the finished backup stored.
func TestEtcdSnapshotRunAgainKeepsTheStoredOne(t *testing.T) {
	p := newPKI(t)
	s := newStore(t)
	first := snapshotStream(8)
	if _, err := Backup(testContext(t), s, prefix, Options{Etcd: p.source(p.serve(t, &member{stream: first}))}); err != nil {
		t.Fatal(err)
	}
	result, err := Backup(testContext(t), s, prefix, Options{Etcd: p.source(p.serve(t, &member{stream: snapshotStream(12)}))})
	if !errors.Is(err, artifact.ErrCommitted) || result.OK {
		t.Fatalf("Backup into a finished part = %+v, %v; want ErrCommitted", result, err)
	}
	_, r, err := artifact.Open(testContext(t), s, prefix)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	stored, err := io.ReadAll(r)
	if err != nil || !bytes.Equal(stored, first) {
		t.Fatalf("the stored snapshot changed (%d bytes, want %d; %v)", len(stored), len(first), err)
	}
}

func TestEtcdSnapshotComesFromTheFirstUsableMember(t *testing.T) {
	p := newPKI(t)
	down := "https://127.0.0.1:1" // nothing listens there
	failing := p.serve(t, &member{statusErr: status.Error(codes.Unavailable, "no leader")})
	learner := p.serve(t, &member{stream: snapshotStream(4), learner: true})
	good := p.serve(t, &member{stream: snapshotStream(4)})
	s := newStore(t)

	if _, err := Backup(testContext(t), s, prefix, Options{Etcd: p.source(down, failing, learner, good)}); err != nil {
		t.Fatal(err)
	}
	descriptor, err := artifact.ReadDescriptor(testContext(t), s, prefix)
	if err != nil {
		t.Fatal(err)
	}
	if descriptor.Etcd.Endpoint != good {
		t.Fatalf("the snapshot came from %s, want %s (the first member that answers and is not a learner)", descriptor.Etcd.Endpoint, good)
	}
}

func TestEtcdSnapshotFailsWhenNoMemberCanBeUsed(t *testing.T) {
	p := newPKI(t)
	learner := p.serve(t, &member{learner: true})
	s := newStore(t)
	_, err := Backup(testContext(t), s, prefix, Options{Etcd: p.source("https://127.0.0.1:1", learner)})
	if err == nil {
		t.Fatal("Backup succeeded without a usable member")
	}
	for _, want := range []string{"127.0.0.1:1", "learner"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error does not say why each member was not used (%q missing): %v", want, err)
		}
	}
	wantNoArtifact(t, s)
}

func TestEtcdClientCertificateProblemsAreReported(t *testing.T) {
	p := newPKI(t)
	other := newPKI(t)
	endpoint := p.serve(t, &member{stream: snapshotStream(4)})
	cases := map[string]*Source{
		"a CA that did not sign the member's certificate": {Endpoints: []string{endpoint}, CACert: other.caFile, Cert: p.certFile, Key: p.keyFile},
		"a client certificate of another CA":              {Endpoints: []string{endpoint}, CACert: p.caFile, Cert: other.certFile, Key: other.keyFile},
		"no client certificate":                           {Endpoints: []string{endpoint}, CACert: p.caFile},
		"a missing CA file":                               {Endpoints: []string{endpoint}, CACert: filepath.Join(t.TempDir(), "ca.crt"), Cert: p.certFile, Key: p.keyFile},
		"a missing key file":                              {Endpoints: []string{endpoint}, CACert: p.caFile, Cert: p.certFile, Key: filepath.Join(t.TempDir(), "client.key")},
		"a CA file without a certificate":                 {Endpoints: []string{endpoint}, CACert: p.keyFile, Cert: p.certFile, Key: p.keyFile},
	}
	for name, src := range cases {
		t.Run(name, func(t *testing.T) {
			s := newStore(t)
			ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
			defer cancel()
			if _, err := Backup(ctx, s, prefix, Options{Etcd: src}); err == nil {
				t.Fatal("Backup succeeded")
			}
			wantNoArtifact(t, s)
		})
	}
}

func TestBackupNeedsExactlyOneSource(t *testing.T) {
	s := newStore(t)
	if _, err := Backup(testContext(t), s, prefix, Options{}); err == nil {
		t.Error("Backup without a source succeeded")
	}
	both := Options{Etcd: &Source{Endpoints: []string{"http://127.0.0.1:1"}}, SQLite: &SQLiteSource{Path: "/x"}}
	if _, err := Backup(testContext(t), s, prefix, both); err == nil {
		t.Error("Backup with two sources succeeded")
	}
	if _, err := Backup(testContext(t), s, prefix, Options{Etcd: &Source{}}); err == nil {
		t.Error("Backup without an endpoint succeeded")
	}
}

func TestTailHasherKeepsTheLastBytesOutOfTheHash(t *testing.T) {
	stream := snapshotStream(3)
	for _, pieceSize := range []int{1, 7, 31, 32, 33, 512, len(stream)} {
		tail := &tailHasher{hash: sha256.New()}
		for rest := stream; len(rest) > 0; {
			n := min(len(rest), pieceSize)
			if _, err := tail.Write(rest[:n]); err != nil {
				t.Fatal(err)
			}
			rest = rest[n:]
		}
		if err := tail.verify(int64(len(stream))); err != nil {
			t.Errorf("written in pieces of %d bytes: verify = %v, want nil", pieceSize, err)
		}
	}
}
