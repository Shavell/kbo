package controller

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
)

func destinationReconciler(t *testing.T, objects ...client.Object) *StorageReconciler {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, appsv1.AddToScheme, kbov1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
	return &StorageReconciler{Client: c, Reader: c, Scheme: scheme, Config: &Config{Namespace: "kbo-system", Image: "kbo:test"}}
}

func credentialsSecret(data map[string]string) *corev1.Secret {
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "kbo-system", Name: "credentials"}, Data: map[string][]byte{}}
	for k, v := range data {
		secret.Data[k] = []byte(v)
	}
	return secret
}

func hostKey(t *testing.T) (string, []byte) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	public, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(public))), pem.EncodeToMemory(block)
}

// gatewayPodEnv returns the environment of the storage's gateway: the plain
// values and, for values from a Secret, "secret:<key>".
func gatewayPodEnv(t *testing.T, r *StorageReconciler) map[string]string {
	t.Helper()
	var deployment appsv1.Deployment
	if err := r.Get(context.Background(), types.NamespacedName{Namespace: "kbo-system", Name: gatewayName("backups")}, &deployment); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{}
	for _, e := range deployment.Spec.Template.Spec.Containers[0].Env {
		env[e.Name] = e.Value
		if ref := e.ValueFrom; ref != nil && ref.SecretKeyRef != nil {
			env[e.Name] = "secret:" + ref.SecretKeyRef.Name + "/" + ref.SecretKeyRef.Key
		}
	}
	return env
}

func TestNewDestinationsCheckTheirReferences(t *testing.T) {
	knownKey, privateKey := hostKey(t)
	encrypted, err := ssh.MarshalPrivateKeyWithPassphrase(ed25519.NewKeyFromSeed(make([]byte, 32)), "", []byte("passphrase"))
	if err != nil {
		t.Fatal(err)
	}
	ref := kbov1.SecretReference{Name: "credentials"}
	azure := &kbov1.AzureStorageSpec{Account: "kbobackups", Container: "backups", CredentialsSecretRef: ref}
	gcs := &kbov1.GCSStorageSpec{Bucket: "kbo-backups", CredentialsSecretRef: ref}
	sftp := &kbov1.SFTPStorageSpec{Host: "files.example.com", Port: 2222, Path: "/upload", Username: "kbo", CredentialsSecretRef: ref,
		KnownHosts: "[files.example.com]:2222 " + knownKey}
	serviceAccount := `{"type": "service_account", "client_email": "kbo@p.iam.gserviceaccount.com", "private_key": "-----BEGIN PRIVATE KEY-----\n"}`

	cases := []struct {
		name   string
		spec   kbov1.BackupStorageSpec
		secret *corev1.Secret
		want   string // the problem's reason, "" for none
	}{
		{"azure without its Secret", kbov1.BackupStorageSpec{Azure: azure}, nil, ReasonSecretNotFound},
		{"azure with neither key", kbov1.BackupStorageSpec{Azure: azure}, credentialsSecret(map[string]string{"other": "x"}), ReasonSecretInvalid},
		{"azure with both keys", kbov1.BackupStorageSpec{Azure: azure},
			credentialsSecret(map[string]string{SecretKeyAzureAccountKey: "a2V5", SecretKeyAzureSASToken: "sv=1&sig=x"}), ReasonSecretInvalid},
		{"azure with a broken SAS token", kbov1.BackupStorageSpec{Azure: azure}, credentialsSecret(map[string]string{SecretKeyAzureSASToken: "sp=r"}), ReasonSecretInvalid},
		{"azure with a shared key", kbov1.BackupStorageSpec{Azure: azure}, credentialsSecret(map[string]string{SecretKeyAzureAccountKey: "a2V5"}), ""},
		{"azure with a SAS token", kbov1.BackupStorageSpec{Azure: azure}, credentialsSecret(map[string]string{SecretKeyAzureSASToken: "?sv=2025-01-05&sig=x"}), ""},
		{"gcs without its Secret", kbov1.BackupStorageSpec{GCS: gcs}, nil, ReasonSecretNotFound},
		{"gcs without the key", kbov1.BackupStorageSpec{GCS: gcs}, credentialsSecret(map[string]string{"key.json": serviceAccount}), ReasonSecretInvalid},
		{"gcs with another credential", kbov1.BackupStorageSpec{GCS: gcs},
			credentialsSecret(map[string]string{SecretKeyGCSServiceAccountKey: `{"type": "external_account"}`}), ReasonSecretInvalid},
		{"gcs with a key", kbov1.BackupStorageSpec{GCS: gcs}, credentialsSecret(map[string]string{SecretKeyGCSServiceAccountKey: serviceAccount}), ""},
		{"sftp without its Secret", kbov1.BackupStorageSpec{SFTP: sftp}, nil, ReasonSecretNotFound},
		{"sftp with an empty Secret", kbov1.BackupStorageSpec{SFTP: sftp}, credentialsSecret(nil), ReasonSecretInvalid},
		{"sftp with a key under a passphrase", kbov1.BackupStorageSpec{SFTP: sftp},
			credentialsSecret(map[string]string{SecretKeySFTPPrivateKey: string(pem.EncodeToMemory(encrypted))}), ReasonSecretInvalid},
		{"sftp with a password", kbov1.BackupStorageSpec{SFTP: sftp}, credentialsSecret(map[string]string{SecretKeySFTPPassword: "secret"}), ""},
		{"sftp with a key", kbov1.BackupStorageSpec{SFTP: sftp}, credentialsSecret(map[string]string{SecretKeySFTPPrivateKey: string(privateKey)}), ""},
	}
	sftpOtherPort := *sftp
	sftpOtherPort.Port = 22
	sftpBroken := *sftp
	sftpBroken.KnownHosts = "files.example.com ssh-ed25519 notbase64"
	cases = append(cases,
		struct {
			name   string
			spec   kbov1.BackupStorageSpec
			secret *corev1.Secret
			want   string
		}{"sftp with known hosts of another port", kbov1.BackupStorageSpec{SFTP: &sftpOtherPort}, credentialsSecret(map[string]string{SecretKeySFTPPassword: "x"}), ReasonKnownHostsInvalid},
		struct {
			name   string
			spec   kbov1.BackupStorageSpec
			secret *corev1.Secret
			want   string
		}{"sftp with broken known hosts", kbov1.BackupStorageSpec{SFTP: &sftpBroken}, credentialsSecret(map[string]string{SecretKeySFTPPassword: "x"}), ReasonKnownHostsInvalid},
	)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var objects []client.Object
			if tc.secret != nil {
				objects = append(objects, tc.secret)
			}
			r := destinationReconciler(t, objects...)
			storage := &kbov1.BackupStorage{ObjectMeta: metav1.ObjectMeta{Name: "backups", UID: "uid"}, Spec: tc.spec}
			trouble, _, err := r.ensure(context.Background(), storage)
			if err != nil {
				t.Fatal(err)
			}
			switch {
			case tc.want == "" && trouble != nil:
				t.Fatalf("problem %s: %s", trouble.Reason, trouble.Message)
			case tc.want != "" && (trouble == nil || trouble.Reason != tc.want):
				t.Fatalf("problem %+v, want reason %s", trouble, tc.want)
			}
			if trouble != nil {
				for _, secret := range []string{"secret", "a2V5", "sig=x", "BEGIN"} {
					if strings.Contains(trouble.Message, secret) {
						t.Fatalf("the message %q shows a credential", trouble.Message)
					}
				}
			}
		})
	}
}

func TestGatewaysOfTheNewDestinations(t *testing.T) {
	knownKey, _ := hostKey(t)
	ref := kbov1.SecretReference{Name: "credentials"}
	cases := []struct {
		name   string
		spec   kbov1.BackupStorageSpec
		secret map[string]string
		target string
		want   map[string]string
	}{
		{
			name: "azure",
			spec: kbov1.BackupStorageSpec{Prefix: "prod", Azure: &kbov1.AzureStorageSpec{Account: "kbobackups", Container: "backups",
				Endpoint: "http://blob-emulator:10000/kbobackups", CredentialsSecretRef: ref}},
			secret: map[string]string{SecretKeyAzureAccountKey: "a2V5"},
			target: "azure://kbobackups/backups/prod",
			want: map[string]string{
				EnvStoreType: "azure", EnvStorePrefix: "prod", EnvAzureAccount: "kbobackups", EnvAzureContainer: "backups",
				EnvAzureEndpoint: "http://blob-emulator:10000/kbobackups",
				EnvAzureKey:      "secret:credentials/" + SecretKeyAzureAccountKey, EnvAzureSASToken: "secret:credentials/" + SecretKeyAzureSASToken,
			},
		},
		{
			name:   "gcs",
			spec:   kbov1.BackupStorageSpec{GCS: &kbov1.GCSStorageSpec{Bucket: "kbo-backups", CredentialsSecretRef: ref}},
			secret: map[string]string{SecretKeyGCSServiceAccountKey: `{"type": "service_account", "client_email": "a@b", "private_key": "PRIVATE KEY"}`},
			target: "gs://kbo-backups",
			want: map[string]string{
				EnvStoreType: "gcs", EnvGCSBucket: "kbo-backups", EnvGCSEndpoint: "",
				EnvGCSCredentials: "secret:credentials/" + SecretKeyGCSServiceAccountKey,
			},
		},
		{
			name: "sftp",
			spec: kbov1.BackupStorageSpec{SFTP: &kbov1.SFTPStorageSpec{Host: "files.example.com", Path: "backups", Username: "kbo",
				CredentialsSecretRef: ref, KnownHosts: knownKey}},
			secret: map[string]string{SecretKeySFTPPassword: "secret"},
			target: "sftp://kbo@files.example.com:22/~/backups",
			want: map[string]string{
				EnvStoreType: "sftp", EnvSFTPHost: "files.example.com", EnvSFTPPort: "22", EnvSFTPPath: "backups", EnvSFTPUser: "kbo",
				EnvSFTPKnownHosts: knownKey,
				EnvSFTPPassword:   "secret:credentials/" + SecretKeySFTPPassword, EnvSFTPPrivateKey: "secret:credentials/" + SecretKeySFTPPrivateKey,
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := destinationReconciler(t, credentialsSecret(tc.secret))
			storage := &kbov1.BackupStorage{ObjectMeta: metav1.ObjectMeta{Name: "backups", UID: "uid"}, Spec: tc.spec}
			if trouble, _, err := r.ensure(context.Background(), storage); err != nil || trouble != nil {
				t.Fatalf("ensure = %+v, %v", trouble, err)
			}
			if got := storageTarget(&storage.Spec); got != tc.target {
				t.Errorf("target %q, want %q", got, tc.target)
			}
			env := gatewayPodEnv(t, r)
			for name, want := range tc.want {
				if got, ok := env[name]; !ok || got != want {
					t.Errorf("%s = %q (set: %v), want %q", name, got, ok, want)
				}
			}
			for name, value := range env {
				if strings.Contains(value, "a2V5") || value == "secret" {
					t.Errorf("%s carries a credential in the pod spec", name)
				}
			}
			var deployment appsv1.Deployment
			if err := r.Get(context.Background(), types.NamespacedName{Namespace: "kbo-system", Name: gatewayName("backups")}, &deployment); err != nil {
				t.Fatal(err)
			}
			for _, v := range deployment.Spec.Template.Spec.Volumes {
				if v.PersistentVolumeClaim != nil {
					t.Errorf("the gateway of a %s storage mounts the claim %s", tc.name, v.PersistentVolumeClaim.ClaimName)
				}
			}
		})
	}
}

// The gateway of every new destination takes the storage's own limit
// (spec.gateway.bandwidth), and a changed limit changes its pod template,
// so that the gateway restarts with it.
func TestGatewaysOfTheNewDestinationsTakeTheGatewayLimit(t *testing.T) {
	knownKey, _ := hostKey(t)
	ref := kbov1.SecretReference{Name: "credentials"}
	cases := map[string]struct {
		spec   kbov1.BackupStorageSpec
		secret map[string]string
	}{
		"azure": {kbov1.BackupStorageSpec{Azure: &kbov1.AzureStorageSpec{Account: "kbobackups", Container: "backups", CredentialsSecretRef: ref}},
			map[string]string{SecretKeyAzureAccountKey: "a2V5"}},
		"gcs": {kbov1.BackupStorageSpec{GCS: &kbov1.GCSStorageSpec{Bucket: "kbo-backups", CredentialsSecretRef: ref}},
			map[string]string{SecretKeyGCSServiceAccountKey: `{"type": "service_account", "client_email": "a@b", "private_key": "PRIVATE KEY"}`}},
		"sftp": {kbov1.BackupStorageSpec{SFTP: &kbov1.SFTPStorageSpec{Host: "files.example.com", Path: "backups", Username: "kbo",
			CredentialsSecretRef: ref, KnownHosts: knownKey}},
			map[string]string{SecretKeySFTPPassword: "secret"}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := destinationReconciler(t, credentialsSecret(tc.secret))
			storage := &kbov1.BackupStorage{ObjectMeta: metav1.ObjectMeta{Name: "backups", UID: "uid"}, Spec: tc.spec}
			for _, step := range []struct {
				bandwidth string
				want      string
			}{{"", ""}, {"200Mi", "209715200"}, {"1Gi", "1073741824"}, {"", ""}} {
				storage.Spec.Gateway.Bandwidth = nil
				if step.bandwidth != "" {
					storage.Spec.Gateway.Bandwidth = quantity(step.bandwidth)
				}
				if trouble, _, err := r.ensure(context.Background(), storage); err != nil || trouble != nil {
					t.Fatalf("ensure = %+v, %v", trouble, err)
				}
				env := gatewayPodEnv(t, r)
				if got := env[EnvBandwidth]; got != step.want || env[EnvStoreType] != name {
					t.Errorf("bandwidth %q: %s=%q %s=%q, want %q and %q", step.bandwidth, EnvBandwidth, got, EnvStoreType, env[EnvStoreType], step.want, name)
				}
			}
		})
	}
}
