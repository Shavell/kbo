package controller

import (
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
)

func TestGatewayOfAnEncryptedStorageSaysWhetherItReadsUnencryptedObjects(t *testing.T) {
	cfg := &Config{Namespace: "kbo-system", Image: "kbo:test"}
	for _, tc := range []struct {
		read *bool
		want string
	}{{nil, "true"}, {new(true), "true"}, {new(false), "false"}} {
		storage := &kbov1.BackupStorage{
			ObjectMeta: metav1.ObjectMeta{Name: "s3"},
			Spec: kbov1.BackupStorageSpec{
				S3:         &kbov1.S3StorageSpec{Endpoint: "https://s3.example", Bucket: "b", CredentialsSecretRef: kbov1.SecretReference{Name: "c"}},
				Encryption: &kbov1.EncryptionSpec{SecretRef: kbov1.SecretReference{Name: "keys"}, ReadUnencrypted: tc.read},
			},
		}
		got, found := "", false
		for _, e := range cfg.gatewayDeployment(storage, "hash").Spec.Template.Spec.Containers[0].Env {
			if e.Name == EnvAgeReadPlain {
				got, found = e.Value, true
			}
		}
		if !found || got != tc.want {
			t.Errorf("readUnencrypted %v: %s = %q (set: %v), want %q", tc.read, EnvAgeReadPlain, got, found, tc.want)
		}
	}
}

func TestGatewayBandwidth(t *testing.T) {
	cfg := &Config{Namespace: "kbo-system", Image: "kbo:test"}
	for _, tc := range []struct {
		bandwidth *resource.Quantity
		want      string
	}{{nil, ""}, {quantity("200Mi"), "209715200"}} {
		storage := &kbov1.BackupStorage{
			ObjectMeta: metav1.ObjectMeta{Name: "nfs"},
			Spec: kbov1.BackupStorageSpec{
				NFS:     &kbov1.NFSStorageSpec{Server: "nfs.example", Path: "/exports/kbo"},
				Gateway: kbov1.GatewaySpec{Bandwidth: tc.bandwidth},
			},
		}
		got := ""
		for _, e := range cfg.gatewayDeployment(storage, "hash").Spec.Template.Spec.Containers[0].Env {
			if e.Name == EnvBandwidth {
				got = e.Value
			}
		}
		if got != tc.want {
			t.Errorf("bandwidth %v: %s = %q, want %q", tc.bandwidth, EnvBandwidth, got, tc.want)
		}
	}
}
