// Package etcd implements the datastore agent: it takes a snapshot of the
// cluster datastore and stores it as an artifact. The datastore is etcd,
// reached over its client API, or the SQLite database of a single-server
// k3s cluster, read from the server's data directory.
package etcd

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"hash"
	"io"
	"log/slog"
	"os"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"
	"go.uber.org/zap"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
	"github.com/Shavell/kbo/internal/agent"
	"github.com/Shavell/kbo/internal/artifact"
	"github.com/Shavell/kbo/internal/layout"
	"github.com/Shavell/kbo/internal/store"
)

const (
	dialTimeout = 10 * time.Second
	// blockSize is the page granularity of an etcd snapshot: the database
	// is a multiple of it, followed by the SHA-256 trailer.
	blockSize = 512
)

// statusTimeout bounds the status request that decides whether a member
// can be used. A member that is down or refuses the certificate takes this
// long to give up on; tests shorten it.
var statusTimeout = 15 * time.Second

// EtcdSource says how to reach etcd.
type EtcdSource struct {
	// Endpoints of the members, for example "https://127.0.0.1:2379". The
	// snapshot is taken from the first one that answers and is not a learner.
	Endpoints []string
	// CACert, Cert and Key are files with the CA certificate and the
	// client certificate and key. All empty means no TLS.
	CACert string
	Cert   string
	Key    string
}

// SQLiteSource says where the SQLite database of a k3s server is.
type SQLiteSource struct {
	// Path of the database file. Its directory must be mounted as a whole:
	// the write-ahead log next to the file holds the newest state.
	Path string
	// WorkDir is a writable directory with room for a copy of the database.
	WorkDir string
}

// Options configure a datastore backup. Exactly one of Etcd and SQLite is set.
type Options struct {
	Etcd   *EtcdSource
	SQLite *SQLiteSource
	// Distribution the agent runs for (K3s, RKE2, Kubeadm, External), for
	// the descriptor.
	Distribution string
	// Node the agent runs on.
	Node string
	// Version of kbo, for the descriptor.
	Version  string
	Artifact artifact.Options
	Log      *slog.Logger
}

// Backup takes the snapshot and stores it as the datastore artifact in the
// directory prefix of s. An error means the artifact has no descriptor.
// When the configured datastore does not exist on this node (a k3s server
// that uses an external database), the Result is a skip with the reason.
func Backup(ctx context.Context, s store.Store, prefix string, opts Options) (agent.Result, error) {
	if opts.Log == nil {
		opts.Log = slog.New(slog.DiscardHandler)
	}
	switch {
	case opts.Etcd != nil && opts.SQLite == nil:
		return backupEtcd(ctx, s, prefix, opts)
	case opts.SQLite != nil && opts.Etcd == nil:
		return backupSQLite(ctx, s, prefix, opts)
	}
	return agent.Result{}, errors.New("exactly one of the etcd and the SQLite source must be configured")
}

func backupEtcd(ctx context.Context, s store.Store, prefix string, opts Options) (agent.Result, error) {
	tlsConfig, err := clientTLS(*opts.Etcd)
	if err != nil {
		return agent.Result{}, err
	}
	cli, status, endpoint, err := connect(ctx, opts.Etcd.Endpoints, tlsConfig)
	if err != nil {
		return agent.Result{}, err
	}
	defer cli.Close()
	opts.Log.Info("taking etcd snapshot", "endpoint", endpoint, "version", status.Version, "dbSize", status.DbSize)

	snapshot, err := cli.SnapshotWithVersion(ctx)
	if err != nil {
		return agent.Result{}, fmt.Errorf("start snapshot on %s: %w", endpoint, err)
	}
	defer snapshot.Snapshot.Close()

	w, err := artifact.NewWriter(ctx, s, prefix, layout.EtcdSnapshotName, opts.Artifact)
	if err != nil {
		return agent.Result{}, err
	}
	// The stream is stored as it arrives, trailer included, and verified
	// on the way: nothing is spooled to disk.
	tail := &tailHasher{hash: sha256.New()}
	n, err := io.Copy(io.MultiWriter(w, tail), snapshot.Snapshot)
	if err == nil {
		err = tail.verify(n)
	}
	if err != nil {
		w.Abort()
		return agent.Result{}, fmt.Errorf("etcd snapshot from %s: %w", endpoint, err)
	}
	descriptor, err := w.Commit(layout.Artifact{
		Kind:     layout.KindEtcd,
		Encoding: layout.EncodingZstd,
		Version:  opts.Version,
		Etcd: &layout.EtcdDetails{
			Datastore:    kbov1.DatastoreEtcd,
			Version:      status.Version,
			Node:         opts.Node,
			Endpoint:     endpoint,
			Revision:     status.Header.GetRevision(),
			Distribution: opts.Distribution,
		},
	})
	if err != nil {
		return agent.Result{}, err
	}
	opts.Log.Info("stored etcd snapshot", "bytes", descriptor.Bytes, "storedBytes", descriptor.StoredBytes, "chunks", len(descriptor.Chunks))
	return agent.Result{
		OK:          true,
		Datastore:   string(kbov1.DatastoreEtcd),
		Version:     status.Version,
		Node:        opts.Node,
		Bytes:       descriptor.Bytes,
		StoredBytes: descriptor.StoredBytes,
	}, nil
}

// connect returns a client for the first endpoint that answers a status
// request and is a voting member, with that status.
func connect(ctx context.Context, endpoints []string, tlsConfig *tls.Config) (*clientv3.Client, *clientv3.StatusResponse, string, error) {
	if len(endpoints) == 0 {
		return nil, nil, "", errors.New("no etcd endpoint is configured")
	}
	var failures []error
	for _, endpoint := range endpoints {
		// One client per endpoint: the snapshot must come from the member
		// whose status was read, not from whichever the balancer picks.
		cli, err := clientv3.New(clientv3.Config{
			Endpoints:   []string{endpoint},
			DialTimeout: dialTimeout,
			TLS:         tlsConfig,
			Logger:      zap.NewNop(),
			Context:     ctx,
		})
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", endpoint, err))
			continue
		}
		sctx, cancel := context.WithTimeout(ctx, statusTimeout)
		status, err := cli.Status(sctx, endpoint)
		cancel()
		switch {
		case err != nil:
			failures = append(failures, fmt.Errorf("%s: %w", endpoint, err))
		case status.IsLearner:
			failures = append(failures, fmt.Errorf("%s: the member is a learner", endpoint))
		default:
			return cli, status, endpoint, nil
		}
		cli.Close()
	}
	return nil, nil, "", fmt.Errorf("no etcd endpoint can be used: %w", errors.Join(failures...))
}

// clientTLS builds the TLS configuration from the source's files.
func clientTLS(src EtcdSource) (*tls.Config, error) {
	if src.CACert == "" && src.Cert == "" && src.Key == "" {
		return nil, nil
	}
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if src.CACert != "" {
		pem, err := os.ReadFile(src.CACert)
		if err != nil {
			return nil, fmt.Errorf("etcd CA certificate: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("etcd CA certificate %s: no PEM certificate found", src.CACert)
		}
		cfg.RootCAs = pool
	}
	if src.Cert != "" || src.Key != "" {
		pair, err := tls.LoadX509KeyPair(src.Cert, src.Key)
		if err != nil {
			return nil, fmt.Errorf("etcd client certificate: %w", err)
		}
		cfg.Certificates = []tls.Certificate{pair}
	}
	return cfg, nil
}

// tailHasher hashes everything written to it except the last 32 bytes,
// which it keeps. An etcd snapshot stream ends with the SHA-256 of all that
// came before; verify compares the two.
type tailHasher struct {
	hash hash.Hash
	tail []byte
}

func (t *tailHasher) Write(p []byte) (int, error) {
	t.tail = append(t.tail, p...)
	if n := len(t.tail) - sha256.Size; n > 0 {
		t.hash.Write(t.tail[:n])
		t.tail = t.tail[:copy(t.tail, t.tail[n:])]
	}
	return len(p), nil
}

// verify checks a finished stream of n bytes.
func (t *tailHasher) verify(n int64) error {
	if n <= sha256.Size || n%blockSize != sha256.Size || len(t.tail) != sha256.Size {
		return fmt.Errorf("the stream of %d bytes is not a complete snapshot: it has no checksum trailer", n)
	}
	if !bytes.Equal(t.hash.Sum(nil), t.tail) {
		return errors.New("the snapshot does not match its checksum trailer")
	}
	return nil
}
