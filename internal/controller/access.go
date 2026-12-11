package controller

import (
	"context"
	"fmt"
	"io"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/Shavell/kbo/internal/gateway"
	"github.com/Shavell/kbo/internal/store"
)

// adminTokenLifetime is how long a token the operator signs for itself is
// valid. It only has to outlive one reconcile.
const adminTokenLifetime = 10 * time.Minute

// storageAccess is what it takes to reach a BackupStorage's gateway: its
// address, the certificate it serves and the key its tokens are signed with.
type storageAccess struct {
	url string
	ca  []byte
	key []byte
}

// loadAccess reads the gateway Secret of a BackupStorage.
func (c *Config) loadAccess(ctx context.Context, reader client.Reader, storage string) (*storageAccess, error) {
	var secret corev1.Secret
	if err := reader.Get(ctx, types.NamespacedName{Namespace: c.Namespace, Name: gatewayName(storage)}, &secret); err != nil {
		return nil, fmt.Errorf("gateway secret of storage %s: %w", storage, err)
	}
	key, cert := secret.Data[SecretKeyTokenKey], secret.Data[SecretKeyTLSCert]
	if len(key) < gateway.KeySize || len(cert) == 0 {
		return nil, fmt.Errorf("gateway secret of storage %s is incomplete", storage)
	}
	return &storageAccess{url: c.gatewayURL(storage), ca: cert, key: key}, nil
}

// token signs a token for the gateway.
func (a *storageAccess) token(access gateway.Access, prefix, subject string, expires time.Time) (string, error) {
	return gateway.Sign(a.key, gateway.Claims{Access: access, Prefix: prefix, Subject: subject, Expires: expires.Unix()})
}

// admin returns a client with full access to the storage, for the operator
// itself. The caller closes it.
func (a *storageAccess) admin(now time.Time, opts ...gateway.Option) (*gateway.Client, error) {
	token, err := a.token(gateway.AccessAdmin, "", "operator", now.Add(adminTokenLifetime))
	if err != nil {
		return nil, err
	}
	return gateway.NewClient(a.url, token, a.ca, opts...)
}

// gatewayOpener opens a client for a storage's gateway. Tests replace it.
type gatewayOpener func(ctx context.Context, storage string) (gatewayClient, error)

// gatewayClient is the part of gateway.Client the operator uses.
type gatewayClient interface {
	store.Store
	Status(ctx context.Context) (gateway.Readiness, error)
	Close()
}

// gatewayCallTimeout bounds every call of the operator to a gateway. A
// gateway whose storage hangs (an NFS server gone from a hard mount) would
// otherwise hold a reconcile, and the runs of other storages waiting for a
// worker, until the client's own timeout of many minutes.
var gatewayCallTimeout = 2 * time.Minute

// openGateway opens a client for a storage's gateway, with open when it is
// set (tests), and bounds each of its calls by gatewayCallTimeout.
func openGateway(ctx context.Context, open gatewayOpener, cfg *Config, reader client.Reader, storage string) (gatewayClient, error) {
	var gw gatewayClient
	if open != nil {
		var err error
		if gw, err = open(ctx, storage); err != nil {
			return nil, err
		}
	} else {
		access, err := cfg.loadAccess(ctx, reader, storage)
		if err != nil {
			return nil, err
		}
		client, err := access.admin(cfg.now())
		if err != nil {
			return nil, err
		}
		gw = client
	}
	return boundedGateway{gatewayClient: gw, timeout: gatewayCallTimeout}, nil
}

// boundedGateway gives each call of a gateway client a deadline.
type boundedGateway struct {
	gatewayClient
	timeout time.Duration
}

func (g boundedGateway) Put(ctx context.Context, key string, r io.Reader) (store.Object, error) {
	ctx, cancel := context.WithTimeout(ctx, g.timeout)
	defer cancel()
	return g.gatewayClient.Put(ctx, key, r)
}

func (g boundedGateway) Get(ctx context.Context, key string) (io.ReadCloser, store.Object, error) {
	ctx, cancel := context.WithTimeout(ctx, g.timeout)
	rc, obj, err := g.gatewayClient.Get(ctx, key)
	if err != nil {
		cancel()
		return nil, obj, err
	}
	return cancelOnClose{ReadCloser: rc, cancel: cancel}, obj, nil
}

func (g boundedGateway) Stat(ctx context.Context, key string) (store.Object, error) {
	ctx, cancel := context.WithTimeout(ctx, g.timeout)
	defer cancel()
	return g.gatewayClient.Stat(ctx, key)
}

func (g boundedGateway) Delete(ctx context.Context, key string) error {
	ctx, cancel := context.WithTimeout(ctx, g.timeout)
	defer cancel()
	return g.gatewayClient.Delete(ctx, key)
}

func (g boundedGateway) DeletePrefix(ctx context.Context, prefix string) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, g.timeout)
	defer cancel()
	return g.gatewayClient.DeletePrefix(ctx, prefix)
}

func (g boundedGateway) List(ctx context.Context, prefix string) (store.Listing, error) {
	ctx, cancel := context.WithTimeout(ctx, g.timeout)
	defer cancel()
	return g.gatewayClient.List(ctx, prefix)
}

func (g boundedGateway) Status(ctx context.Context) (gateway.Readiness, error) {
	ctx, cancel := context.WithTimeout(ctx, g.timeout)
	defer cancel()
	return g.gatewayClient.Status(ctx)
}

// cancelOnClose ends the deadline of a read when the reader is closed.
type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c cancelOnClose) Close() error {
	defer c.cancel()
	return c.ReadCloser.Close()
}
