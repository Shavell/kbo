package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/Shavell/kbo/internal/gateway"
)

func TestReadAccessSecretFollowsTheGatewaySecrets(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	r := &StorageReconciler{Client: c, Scheme: scheme, Config: &Config{Namespace: "kbo-system"}}
	ctx := context.Background()
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	dataOf := func(storage string) map[string][]byte {
		t.Helper()
		data, _, err := gatewaySecretData(nil, (&Config{Namespace: "kbo-system"}).gatewayDNSNames(storage), now)
		if err != nil {
			t.Fatal(err)
		}
		if string(data[SecretKeyReaderTokenKey]) == string(data[SecretKeyTokenKey]) {
			t.Fatal("the reader key is the token key")
		}
		return data
	}
	s3, nfs := dataOf("s3"), dataOf("nfs")
	for storage, data := range map[string]map[string][]byte{"s3": s3, "nfs": nfs} {
		if err := r.ensureReadAccess(ctx, storage, data); err != nil {
			t.Fatal(err)
		}
	}
	// Twice changes nothing.
	if err := r.ensureReadAccess(ctx, "s3", s3); err != nil {
		t.Fatal(err)
	}

	var secret corev1.Secret
	if err := c.Get(ctx, types.NamespacedName{Namespace: "kbo-system", Name: ReadAccessSecret}, &secret); err != nil {
		t.Fatal(err)
	}
	if len(secret.Data) != 4 || string(secret.Data["s3.reader-token-key"]) != string(s3[SecretKeyReaderTokenKey]) ||
		string(secret.Data["nfs.tls.crt"]) != string(nfs[SecretKeyTLSCert]) {
		t.Fatalf("read access secret has the keys %v", keysOf(secret.Data))
	}
	for key, value := range secret.Data {
		if string(value) == string(s3[SecretKeyTokenKey]) || string(value) == string(nfs[SecretKeyTokenKey]) ||
			string(value) == string(s3[SecretKeyTLSKey]) || string(value) == string(nfs[SecretKeyTLSKey]) {
			t.Fatalf("%s holds a token key or the certificate's private key", key)
		}
	}

	// A reader signs read tokens with the reader key; the gateway takes them.
	reader, err := OpenReader(ctx, c, "kbo-system", "s3", "backups/b1", "test", now, now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	reader.Close()
	if _, err := OpenReader(ctx, c, "kbo-system", "s3", "", "test", now, now.Add(time.Minute)); err == nil {
		t.Error("a reader without a prefix was opened")
	}
	if _, err := OpenReader(ctx, c, "kbo-system", "s3", "backups/b1", "test", now, now.Add(2*ReadAccessTokenLifetime)); err == nil {
		t.Error("a reader with a long-lived token was opened")
	}

	if err := r.removeReadAccess(ctx, "s3"); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, types.NamespacedName{Namespace: "kbo-system", Name: ReadAccessSecret}, &secret); err != nil {
		t.Fatal(err)
	}
	if _, ok := secret.Data["s3.reader-token-key"]; ok || len(secret.Data) != 2 {
		t.Fatalf("after removing s3 the secret has %v", keysOf(secret.Data))
	}
	if _, err := OpenReader(ctx, c, "kbo-system", "s3", "backups/b1", "test", now, now.Add(time.Minute)); err == nil ||
		!strings.Contains(err.Error(), "no entry for storage s3") {
		t.Errorf("reader of a removed storage: %v", err)
	}
}

func TestReaderTokensVerifyOnlyWithTheReaderKey(t *testing.T) {
	data, _, err := gatewaySecretData(nil, []string{"kbo-gateway-s3"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	access := &storageAccess{key: data[SecretKeyReaderTokenKey]}
	token, err := access.token(gateway.AccessRead, "backups/b1", "test", time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := gateway.VerifyWithReader(data[SecretKeyTokenKey], data[SecretKeyReaderTokenKey], token, time.Now()); err != nil {
		t.Fatalf("the gateway refuses a reader token: %v", err)
	}
	if _, err := gateway.Verify(data[SecretKeyTokenKey], token, time.Now()); err == nil {
		t.Fatal("a reader token verifies with the token key")
	}
}

func keysOf(m map[string][]byte) []string {
	var keys []string
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}
