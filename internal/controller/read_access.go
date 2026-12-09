package controller

import (
	"bytes"
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/Shavell/kbo/internal/gateway"
)

// ReadAccessSecret is the Secret in the operator namespace with what a
// reader outside the operator needs to read a storage through its gateway:
// for every BackupStorage the gateway's reader key, which signs read tokens
// only, and the certificate the gateway serves. Granting get on this one
// Secret lets a component (the MCP server) read backups without ever
// holding storage credentials or a key that signs writes or deletions.
const ReadAccessSecret = "kbo-read-access"

// readAccessKeys returns the keys of a storage's entries in the read access
// Secret. Storage names are DNS subdomains, so the keys are valid.
func readAccessKeys(storage string) (key, cert string) {
	return storage + "." + SecretKeyReaderTokenKey, storage + "." + SecretKeyTLSCert
}

// ensureReadAccess puts the reader key and certificate from the gateway
// Secret data of a storage into the read access Secret. The Secret is
// shared by all storages, so it is changed with retries on conflicts and
// has no owner. Two storages reconciled at once (or a cache that has not
// seen the Secret yet) may both try to create it; the loser retries.
func (r *StorageReconciler) ensureReadAccess(ctx context.Context, storage string, gatewayData map[string][]byte) error {
	keyName, certName := readAccessKeys(storage)
	key, cert := gatewayData[SecretKeyReaderTokenKey], gatewayData[SecretKeyTLSCert]
	name := types.NamespacedName{Namespace: r.Config.Namespace, Name: ReadAccessSecret}
	return retry.OnError(retry.DefaultRetry, conflictOrExists, func() error {
		var secret corev1.Secret
		err := r.Get(ctx, name, &secret)
		if apierrors.IsNotFound(err) {
			secret = corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: name.Name, Namespace: name.Namespace, Labels: commonLabels(RoleGateway)},
				Type:       corev1.SecretTypeOpaque,
				Data:       map[string][]byte{keyName: key, certName: cert},
			}
			return r.Create(ctx, &secret)
		}
		if err != nil {
			return err
		}
		if bytes.Equal(secret.Data[keyName], key) && bytes.Equal(secret.Data[certName], cert) {
			return nil
		}
		if secret.Data == nil {
			secret.Data = map[string][]byte{}
		}
		secret.Data[keyName], secret.Data[certName] = key, cert
		return r.Update(ctx, &secret)
	})
}

// removeReadAccess deletes the entries of a storage from the read access
// Secret, and the Secret once no storage has entries left. It reads the
// Secret from the API server: a cache that has not seen the entries just
// added would leave them behind for good.
func (r *StorageReconciler) removeReadAccess(ctx context.Context, storage string) error {
	keyName, certName := readAccessKeys(storage)
	name := types.NamespacedName{Namespace: r.Config.Namespace, Name: ReadAccessSecret}
	reader := client.Reader(r.Client)
	if r.Reader != nil {
		reader = r.Reader
	}
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var secret corev1.Secret
		if err := reader.Get(ctx, name, &secret); err != nil {
			return client.IgnoreNotFound(err)
		}
		_, hasKey := secret.Data[keyName]
		_, hasCert := secret.Data[certName]
		if !hasKey && !hasCert {
			return nil
		}
		delete(secret.Data, keyName)
		delete(secret.Data, certName)
		if len(secret.Data) == 0 {
			// Only this version: a storage that added its entries
			// meanwhile makes the deletion fail with a conflict.
			err := r.Delete(ctx, &secret, client.Preconditions{UID: &secret.UID, ResourceVersion: &secret.ResourceVersion})
			return client.IgnoreNotFound(err)
		}
		return r.Update(ctx, &secret)
	})
}

// conflictOrExists reports the errors of a write that lost a race.
func conflictOrExists(err error) bool {
	return apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err)
}

// ReadAccessTokenLifetime bounds the lifetime of a read token signed with
// a reader key; OpenReader refuses a longer one.
const ReadAccessTokenLifetime = time.Hour

// OpenReader returns a client of a storage's gateway that may only read
// below prefix, until expires. Its token is signed with the storage's
// reader key from the read access Secret in namespace (the operator
// namespace), so the caller needs get on that Secret and nothing else. The
// caller closes the client.
func OpenReader(ctx context.Context, reader client.Reader, namespace, storage, prefix, subject string, now, expires time.Time) (*gateway.Client, error) {
	if prefix == "" {
		return nil, fmt.Errorf("a reader needs a prefix")
	}
	if expires.Sub(now) > ReadAccessTokenLifetime {
		return nil, fmt.Errorf("a read token may live at most %s", ReadAccessTokenLifetime)
	}
	var secret corev1.Secret
	if err := reader.Get(ctx, types.NamespacedName{Namespace: namespace, Name: ReadAccessSecret}, &secret); err != nil {
		return nil, fmt.Errorf("read access secret %s/%s: %w", namespace, ReadAccessSecret, err)
	}
	keyName, certName := readAccessKeys(storage)
	key, cert := secret.Data[keyName], secret.Data[certName]
	if len(key) < gateway.KeySize || len(cert) == 0 {
		return nil, fmt.Errorf("read access secret %s/%s has no entry for storage %s", namespace, ReadAccessSecret, storage)
	}
	access := &storageAccess{url: gatewayURLIn(namespace, storage), ca: cert, key: key}
	token, err := access.token(gateway.AccessRead, prefix, subject, expires)
	if err != nil {
		return nil, err
	}
	return gateway.NewClient(access.url, token, access.ca)
}
