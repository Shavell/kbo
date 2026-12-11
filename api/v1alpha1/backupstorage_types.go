package v1alpha1

import (
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// StorageType names the kind of destination a BackupStorage describes.
type StorageType string

const (
	// StorageTypeS3 is an S3-compatible object storage.
	StorageTypeS3 StorageType = "S3"
	// StorageTypeNFS is a directory of an NFS export.
	StorageTypeNFS StorageType = "NFS"
	// StorageTypePVC is a PersistentVolumeClaim of the operator namespace.
	StorageTypePVC StorageType = "PVC"
	// StorageTypeAzure is a container of Azure Blob Storage.
	StorageTypeAzure StorageType = "Azure"
	// StorageTypeGCS is a bucket of Google Cloud Storage.
	StorageTypeGCS StorageType = "GCS"
	// StorageTypeSFTP is a directory of an SFTP server.
	StorageTypeSFTP StorageType = "SFTP"
)

// DefaultSyncPeriod is how often a storage is scanned for backups to import
// when spec.syncPeriod is unset.
const DefaultSyncPeriod = 10 * time.Minute

// BackupStorageSpec describes where backups are stored. Exactly one of s3,
// nfs, pvc, azure, gcs and sftp is set.
// +kubebuilder:validation:XValidation:rule="(has(self.s3) ? 1 : 0) + (has(self.nfs) ? 1 : 0) + (has(self.pvc) ? 1 : 0) + (has(self.azure) ? 1 : 0) + (has(self.gcs) ? 1 : 0) + (has(self.sftp) ? 1 : 0) == 1",message="exactly one of s3, nfs, pvc, azure, gcs and sftp must be set"
type BackupStorageSpec struct {
	// S3 stores backups in a bucket of an S3-compatible object storage.
	// +optional
	S3 *S3StorageSpec `json:"s3,omitempty"`

	// NFS stores backups in a directory of an NFS export.
	// +optional
	NFS *NFSStorageSpec `json:"nfs,omitempty"`

	// PVC stores backups in a PersistentVolumeClaim of the operator
	// namespace, for example a volume of a shared file system.
	// +optional
	PVC *PVCStorageSpec `json:"pvc,omitempty"`

	// Azure stores backups in a container of Azure Blob Storage.
	// +optional
	Azure *AzureStorageSpec `json:"azure,omitempty"`

	// GCS stores backups in a bucket of Google Cloud Storage.
	// +optional
	GCS *GCSStorageSpec `json:"gcs,omitempty"`

	// SFTP stores backups in a directory of an SFTP server.
	// +optional
	SFTP *SFTPStorageSpec `json:"sftp,omitempty"`

	// Prefix is a path below the bucket, container, export, volume or
	// directory under which everything is stored, for example
	// "clusters/production". Use a prefix per cluster when several clusters
	// share one destination.
	// +optional
	// +kubebuilder:validation:MaxLength=512
	// +kubebuilder:validation:Pattern=`^([A-Za-z0-9][A-Za-z0-9._-]*)(/[A-Za-z0-9][A-Za-z0-9._-]*)*$|^$`
	Prefix string `json:"prefix,omitempty"`

	// ReadOnly makes the operator only read from the storage: backups found
	// there are imported and can be restored; nothing is written or deleted.
	// Use it on a cluster that restores what another cluster backs up.
	// +optional
	ReadOnly bool `json:"readOnly,omitempty"`

	// SyncPeriod is how often the storage is scanned for backups that are
	// not known to this cluster; they are imported as Backup objects. "0s"
	// turns the scan off. Defaults to 10m.
	// +optional
	SyncPeriod *metav1.Duration `json:"syncPeriod,omitempty"`

	// Encryption encrypts every object before it reaches the storage. The
	// keys stay in the storage gateway; no other pod sees them.
	// +optional
	Encryption *EncryptionSpec `json:"encryption,omitempty"`

	// Gateway tunes the storage gateway pod, the only pod that holds the
	// credentials of this storage or mounts it.
	// +optional
	Gateway GatewaySpec `json:"gateway,omitempty"`
}

// S3AddressingStyle selects how the bucket is addressed.
// +kubebuilder:validation:Enum=Auto;Path;VirtualHosted
type S3AddressingStyle string

const (
	// S3AddressingAuto picks virtual-hosted addressing for known public
	// endpoints and path addressing otherwise.
	S3AddressingAuto S3AddressingStyle = "Auto"
	// S3AddressingPath addresses the bucket as https://endpoint/bucket.
	S3AddressingPath S3AddressingStyle = "Path"
	// S3AddressingVirtualHosted addresses the bucket as https://bucket.endpoint.
	S3AddressingVirtualHosted S3AddressingStyle = "VirtualHosted"
)

// S3StorageSpec describes a bucket of an S3-compatible object storage.
type S3StorageSpec struct {
	// Endpoint is the URL of the S3 API, for example
	// "https://s3.eu-central-1.amazonaws.com" or
	// "http://objects.storage.svc:9000". The scheme decides whether TLS is used.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:Pattern=`^https?://[^\s/?#]+/?$`
	Endpoint string `json:"endpoint"`

	// Bucket that holds the backups. It must exist.
	// +kubebuilder:validation:MinLength=3
	// +kubebuilder:validation:MaxLength=63
	Bucket string `json:"bucket"`

	// Region of the bucket. Most S3-compatible servers accept any value;
	// defaults to "us-east-1".
	// +optional
	// +kubebuilder:validation:MaxLength=64
	Region string `json:"region,omitempty"`

	// AddressingStyle selects path or virtual-hosted bucket addressing.
	// +optional
	// +kubebuilder:default=Auto
	AddressingStyle S3AddressingStyle `json:"addressingStyle,omitempty"`

	// CredentialsSecretRef names a Secret in the operator namespace with the
	// keys "accessKeyId" and "secretAccessKey" and optionally "sessionToken".
	CredentialsSecretRef SecretReference `json:"credentialsSecretRef"`

	// CABundleSecretRef names a Secret key with PEM certificates of the
	// certificate authorities to trust for the endpoint, in addition to the
	// system ones.
	// +optional
	CABundleSecretRef *SecretKeyReference `json:"caBundleSecretRef,omitempty"`

	// InsecureSkipTLSVerify turns off verification of the endpoint's TLS
	// certificate. Use it only for tests.
	// +optional
	InsecureSkipTLSVerify bool `json:"insecureSkipTLSVerify,omitempty"`
}

// NFSStorageSpec describes a directory of an NFS export. The nodes that run
// the storage gateway need an NFS client, as for every NFS volume.
type NFSStorageSpec struct {
	// Server is the host name or IP address of the NFS server.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Server string `json:"server"`

	// Path is the exported directory, for example "/exports/backups".
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=1024
	// +kubebuilder:validation:Pattern=`^/`
	Path string `json:"path"`

	// MountOptions are passed to the mount, for example ["nfsvers=4.1"].
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=32
	MountOptions []string `json:"mountOptions,omitempty"`
}

// PVCStorageSpec names a PersistentVolumeClaim of the operator namespace.
type PVCStorageSpec struct {
	// ClaimName is the name of the PersistentVolumeClaim.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	ClaimName string `json:"claimName"`
}

// AzureStorageSpec describes a container of Azure Blob Storage.
type AzureStorageSpec struct {
	// Account is the name of the storage account.
	// +kubebuilder:validation:MinLength=3
	// +kubebuilder:validation:MaxLength=24
	// +kubebuilder:validation:Pattern=`^[a-z0-9]+$`
	Account string `json:"account"`

	// Container that holds the backups. It must exist.
	// +kubebuilder:validation:MinLength=3
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9](-?[a-z0-9])*$`
	Container string `json:"container"`

	// Endpoint is the URL of the account's Blob service. Defaults to
	// "https://<account>.blob.core.windows.net". Set it for another cloud,
	// for example "https://<account>.blob.core.usgovcloudapi.net", or for an
	// emulator that addresses accounts by path, for example
	// "http://blob-emulator:10000/<account>".
	// +optional
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:Pattern=`^https?://[^\s?#]+$`
	Endpoint string `json:"endpoint,omitempty"`

	// CredentialsSecretRef names a Secret in the operator namespace with
	// exactly one of the keys "accountKey" (a shared key of the account)
	// and "sasToken" (a shared access signature that allows read, add,
	// create, write, delete and list on the container).
	CredentialsSecretRef SecretReference `json:"credentialsSecretRef"`
}

// GCSStorageSpec describes a bucket of Google Cloud Storage.
type GCSStorageSpec struct {
	// Bucket that holds the backups. It must exist.
	// +kubebuilder:validation:MinLength=3
	// +kubebuilder:validation:MaxLength=222
	// +kubebuilder:validation:Pattern=`^[a-z0-9][a-z0-9._-]*[a-z0-9]$`
	Bucket string `json:"bucket"`

	// Endpoint is the URL of the JSON API, for a private endpoint or an
	// emulator, for example "http://gcs-emulator:4443". When the URL has no
	// path, "/storage/v1/" is appended. Defaults to Google's endpoint.
	// +optional
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:Pattern=`^https?://[^\s?#]+$`
	Endpoint string `json:"endpoint,omitempty"`

	// CredentialsSecretRef names a Secret in the operator namespace with
	// the key "serviceAccountKey": the JSON key of a service account that
	// may read, create and delete objects in the bucket.
	CredentialsSecretRef SecretReference `json:"credentialsSecretRef"`
}

// SFTPStorageSpec describes a directory of an SFTP server. The server's
// host key is always verified against knownHosts.
type SFTPStorageSpec struct {
	// Host is the host name or IP address of the server.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[^\s/@\[\]]+$`
	Host string `json:"host"`

	// Port of the server's SSH service.
	// +optional
	// +kubebuilder:default=22
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port,omitempty"`

	// Path is the directory that holds the backups, absolute or relative
	// to the login directory, for example "/upload/backups". It must exist.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=1024
	Path string `json:"path"`

	// Username to log in as.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	Username string `json:"username"`

	// CredentialsSecretRef names a Secret in the operator namespace with
	// the key "password", the key "privateKey" (a private key without a
	// passphrase, in OpenSSH or PEM format) or both; the key is tried
	// first.
	CredentialsSecretRef SecretReference `json:"credentialsSecretRef"`

	// KnownHosts pins the server's host key: lines in the format of an
	// OpenSSH known_hosts file, as "ssh-keyscan -p <port> <host>" prints
	// them, or bare public keys ("ssh-ed25519 AAAA…"), which stand for
	// this server whatever its name. "@cert-authority" lines accept host
	// certificates of that authority, "@revoked" lines refuse a key. The
	// connection is refused unless the server proves one of the keys;
	// host key verification cannot be turned off.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=65536
	KnownHosts string `json:"knownHosts"`
}

// PortOrDefault returns the port, 22 when it is not set.
func (s *SFTPStorageSpec) PortOrDefault() int32 {
	if s.Port == 0 {
		return 22
	}
	return s.Port
}

// EncryptionSpec configures the encryption of a storage's objects with
// age: X25519 public-key encryption with authenticated chunks.
type EncryptionSpec struct {
	// SecretRef names a Secret in the operator namespace with the key
	// "identity": one or more age identities ("AGE-SECRET-KEY-1…", one per
	// line, as age-keygen writes them). Objects are encrypted to each
	// identity's public key and decrypted with any of them, so keys can be
	// rotated by adding the new identity first. The optional key
	// "recipients" lists more public keys ("age1…", one per line) that can
	// decrypt every object, such as a recovery key kept offline.
	SecretRef SecretReference `json:"secretRef"`

	// ReadUnencrypted reads objects of the storage that are not encrypted,
	// such as backups written before encryption was turned on. Whoever may
	// write to the storage can make such an object without any key, so a
	// storage that holds only encrypted backups should set it to false:
	// an unencrypted object is then an error, never data.
	// +optional
	// +kubebuilder:default=true
	ReadUnencrypted *bool `json:"readUnencrypted,omitempty"`
}

// ReadsUnencrypted reports whether objects that are not encrypted are read.
func (e *EncryptionSpec) ReadsUnencrypted() bool { return isTrue(e.ReadUnencrypted) }

// GatewaySpec tunes the storage gateway pod of a BackupStorage.
type GatewaySpec struct {
	// Resources of the gateway container.
	// +optional
	Resources *corev1.ResourceRequirements `json:"resources,omitempty"`

	// NodeSelector of the gateway pod.
	// +optional
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`

	// Tolerations of the gateway pod.
	// +optional
	// +listType=atomic
	Tolerations []corev1.Toleration `json:"tolerations,omitempty"`

	// RunAsUser is the user ID the gateway runs as; it must be allowed to
	// write to an NFS export or volume. Defaults to 65532.
	// +optional
	// +kubebuilder:validation:Minimum=1
	RunAsUser *int64 `json:"runAsUser,omitempty"`

	// RunAsGroup is the group ID the gateway runs as. Defaults to 65532.
	// +optional
	// +kubebuilder:validation:Minimum=1
	RunAsGroup *int64 `json:"runAsGroup,omitempty"`

	// FSGroup is set as the pod's fsGroup, for volumes that support it.
	// Defaults to the group the gateway runs as.
	// +optional
	// +kubebuilder:validation:Minimum=1
	FSGroup *int64 `json:"fsGroup,omitempty"`

	// Bandwidth bounds the object data the gateway receives and sends, all
	// requests together (every Backup, Restore and reader of the storage),
	// in bytes per second: a quantity such as "200Mi", at least 1Mi.
	// Listings, deletions and the gateway's own probes are not limited.
	// The limit of a Backup or Restore (spec.bandwidth) applies as well.
	// Changing it restarts the gateway. Unset means no limit.
	// +optional
	// +kubebuilder:validation:XValidation:rule="type(self) == int ? self >= 1048576 : isQuantity(self) && quantity(self).compareTo(quantity('1Mi')) >= 0",message="bandwidth must be at least 1Mi (bytes per second)"
	Bandwidth *resource.Quantity `json:"bandwidth,omitempty"`
}

// BackupStoragePhase summarises the state of a BackupStorage.
// +kubebuilder:validation:Enum=Pending;Ready;Unavailable
type BackupStoragePhase string

const (
	// BackupStoragePending: the gateway is being deployed.
	BackupStoragePending BackupStoragePhase = "Pending"
	// BackupStorageReady: the gateway runs and the storage answered the last probe.
	BackupStorageReady BackupStoragePhase = "Ready"
	// BackupStorageUnavailable: the gateway does not run or the storage cannot be used.
	BackupStorageUnavailable BackupStoragePhase = "Unavailable"
)

// BackupStorageStatus is the observed state of a BackupStorage.
type BackupStorageStatus struct {
	// ObservedGeneration is the generation the status was computed for.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Phase summarises the conditions.
	// +optional
	Phase BackupStoragePhase `json:"phase,omitempty"`

	// Type is the kind of destination: S3, NFS, PVC, Azure, GCS or SFTP.
	// +optional
	Type StorageType `json:"type,omitempty"`

	// Encrypted says that the gateway encrypts what it stores.
	// +optional
	Encrypted bool `json:"encrypted,omitempty"`

	// Target is a display form of the destination, for example
	// "s3://bucket/prefix", "nfs://server/path" or
	// "sftp://user@host:22/path".
	// +optional
	Target string `json:"target,omitempty"`

	// Message explains the phase when the storage is not ready. While it is
	// ready, it names a gateway update that waits for the runs that use the
	// storage.
	// +optional
	Message string `json:"message,omitempty"`

	// GatewayURL is the in-cluster address of the storage gateway.
	// +optional
	GatewayURL string `json:"gatewayURL,omitempty"`

	// LastProbeTime is when the storage was last probed by writing, reading
	// and deleting a small object.
	// +optional
	LastProbeTime *metav1.Time `json:"lastProbeTime,omitempty"`

	// LastSyncTime is when the storage was last scanned for backups to import.
	// +optional
	LastSyncTime *metav1.Time `json:"lastSyncTime,omitempty"`

	// Backups is the number of complete backups found in the storage at the last scan.
	// +optional
	Backups int32 `json:"backups,omitempty"`

	// Conditions: Ready and GatewayUpToDate.
	// +optional
	// +listType=map
	// +listMapKey=type
	// +patchStrategy=merge
	// +patchMergeKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`
}

// BackupStorage is a destination for backups: a bucket of an S3-compatible
// object storage, a directory of an NFS export, a PersistentVolumeClaim, a
// container of Azure Blob Storage, a bucket of Google Cloud Storage or a
// directory of an SFTP server. The operator runs one storage gateway pod
// per BackupStorage; it is the only pod that holds the credentials or
// mounts the destination.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:validation:XValidation:rule="self.metadata.name.size() <= 40 && self.metadata.name.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')",message="the name must be a DNS label of at most 40 characters"
// +kubebuilder:resource:scope=Cluster,shortName=kbst,categories=kbo
// +kubebuilder:printcolumn:name="Type",type=string,JSONPath=`.status.type`
// +kubebuilder:printcolumn:name="Target",type=string,JSONPath=`.status.target`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Encrypted",type=boolean,JSONPath=`.status.encrypted`,priority=1
// +kubebuilder:printcolumn:name="Backups",type=integer,JSONPath=`.status.backups`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:printcolumn:name="Message",type=string,JSONPath=`.status.message`,priority=1
type BackupStorage struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   BackupStorageSpec   `json:"spec"`
	Status BackupStorageStatus `json:"status,omitempty"`
}

// BackupStorageList is a list of BackupStorage objects.
// +kubebuilder:object:root=true
type BackupStorageList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []BackupStorage `json:"items"`
}

// Type returns the kind of destination the spec describes.
func (s *BackupStorageSpec) Type() StorageType {
	switch {
	case s.S3 != nil:
		return StorageTypeS3
	case s.NFS != nil:
		return StorageTypeNFS
	case s.PVC != nil:
		return StorageTypePVC
	case s.Azure != nil:
		return StorageTypeAzure
	case s.GCS != nil:
		return StorageTypeGCS
	case s.SFTP != nil:
		return StorageTypeSFTP
	}
	return ""
}

// SyncEvery returns the scan period, or 0 when the scan is turned off.
func (s *BackupStorageSpec) SyncEvery() time.Duration {
	return durationOr(s.SyncPeriod, metav1.Duration{Duration: DefaultSyncPeriod}).Duration
}
