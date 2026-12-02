package controller

import (
	"context"
	"fmt"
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
func (a *storageAccess) admin(now time.Time) (*gateway.Client, error) {
	token, err := a.token(gateway.AccessAdmin, "", "operator", now.Add(adminTokenLifetime))
	if err != nil {
		return nil, err
	}
	return gateway.NewClient(a.url, token, a.ca)
}

// gatewayOpener opens a client for a storage's gateway. Tests replace it.
type gatewayOpener func(ctx context.Context, storage string) (gatewayClient, error)

// gatewayClient is the part of gateway.Client the operator uses.
type gatewayClient interface {
	store.Store
	Status(ctx context.Context) (gateway.Readiness, error)
	Close()
}
