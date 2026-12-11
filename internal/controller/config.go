// Package controller holds the operator: the reconcilers of BackupStorage,
// Backup, BackupSchedule and Restore, and what they share — the names and
// specifications of the pods they create, the gateway's certificate and
// tokens, and the reading of agent results (docs/design.md §6).
package controller

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
	"github.com/Shavell/kbo/internal/gateway"
)

// Roles of the pods kbo creates: the value of the component label.
const (
	RoleGateway       = "gateway"
	RoleEtcd          = "etcd"
	RoleManifests     = "manifests"
	RoleVolumeBackup  = "volume-backup"
	RoleVolumeRestore = "volume-restore"
	// RoleVolumeSnapshot labels the VolumeSnapshots and temporary claims
	// of volumes read from a snapshot.
	RoleVolumeSnapshot   = kbov1.ComponentVolumeSnapshot
	RoleManifestsRestore = "manifests-restore"
)

// Environment variables of agents (docs/design.md §5.1) and of the gateway.
const (
	EnvGatewayURL   = "KBO_GATEWAY_URL"
	EnvGatewayCA    = "KBO_GATEWAY_CA"
	EnvGatewayToken = "KBO_GATEWAY_TOKEN"
	EnvPrefix       = "KBO_PREFIX"
	EnvSpec         = "KBO_SPEC"
	// EnvApplications holds spec.applications of a Backup as JSON, for
	// the manifests agent.
	EnvApplications = "KBO_APPLICATIONS"
	EnvChunkSize    = "KBO_CHUNK_SIZE"
	EnvNodeName     = "KBO_NODE_NAME"
	EnvReportToken  = "KBO_REPORT_TOKEN"
	EnvReportPrefix = "KBO_REPORT_PREFIX"
	EnvName         = "KBO_NAME"
	EnvBackup       = "KBO_BACKUP"
	EnvStage        = "KBO_STAGE"
	EnvNamespace    = "KBO_NAMESPACE"
	EnvClaim        = "KBO_CLAIM"
	EnvRunAs        = "KBO_RUN_AS"
	EnvVolumeMethod = "KBO_VOLUME_METHOD"
	EnvOverwrite    = "KBO_OVERWRITE"
	// An incremental volume copy: the parent's backup, its artifact
	// directory and a read token for it, and how changes are detected.
	EnvParentBackup    = "KBO_PARENT_BACKUP"
	EnvParentPrefix    = "KBO_PARENT_PREFIX"
	EnvParentToken     = "KBO_PARENT_TOKEN"
	EnvChangeDetection = "KBO_CHANGE_DETECTION"
	// A volume read from a snapshot: when the VolumeSnapshot object was
	// created (RFC 3339), which is not later than the snapshot itself.
	EnvSnapshotTime = "KBO_SNAPSHOT_TIME"
	// The restore of an incremental volume copy: its chain of parents, the
	// full copy first, as JSON (ChainLink), and the backup restored from.
	EnvChain        = "KBO_CHAIN"
	EnvDistribution = "KBO_DISTRIBUTION"
	// EnvBandwidth holds the bytes per second a process may transfer: for
	// an agent its share of the run's spec.bandwidth, for a gateway the
	// storage's spec.gateway.bandwidth.
	EnvBandwidth = "KBO_BANDWIDTH"
	// EnvCompression holds the run's spec.compression for the agents that
	// store data.
	EnvCompression = "KBO_COMPRESSION"
	// The restore of some paths of a volume: the paths as a JSON list, and
	// the directory of the target claim they go into.
	EnvPaths      = "KBO_PATHS"
	EnvTargetPath = "KBO_TARGET_PATH"

	EnvDatastore     = "KBO_DATASTORE"
	EnvEtcdEndpoints = "KBO_ETCD_ENDPOINTS"
	EnvEtcdCACert    = "KBO_ETCD_CACERT"
	EnvEtcdCert      = "KBO_ETCD_CERT"
	EnvEtcdKey       = "KBO_ETCD_KEY"
	EnvSQLitePath    = "KBO_SQLITE_PATH"
	EnvWorkDir       = "KBO_WORK_DIR"

	EnvStoreType       = "KBO_STORE"
	EnvStorePrefix     = "KBO_STORE_PREFIX"
	EnvReadOnly        = "KBO_READ_ONLY"
	EnvFSRoot          = "KBO_FS_ROOT"
	EnvS3Endpoint      = "KBO_S3_ENDPOINT"
	EnvS3Bucket        = "KBO_S3_BUCKET"
	EnvS3Region        = "KBO_S3_REGION"
	EnvS3Addressing    = "KBO_S3_ADDRESSING_STYLE"
	EnvS3CAFile        = "KBO_S3_CA_FILE"
	EnvS3SkipTLSVerify = "KBO_S3_INSECURE_SKIP_TLS_VERIFY"
	EnvS3AccessKey     = "AWS_ACCESS_KEY_ID"
	EnvS3SecretKey     = "AWS_SECRET_ACCESS_KEY"
	EnvS3SessionToken  = "AWS_SESSION_TOKEN"
	EnvAzureAccount    = "KBO_AZURE_ACCOUNT"
	EnvAzureContainer  = "KBO_AZURE_CONTAINER"
	EnvAzureEndpoint   = "KBO_AZURE_ENDPOINT"
	EnvAzureKey        = "AZURE_STORAGE_KEY"
	EnvAzureSASToken   = "AZURE_STORAGE_SAS_TOKEN"
	EnvGCSBucket       = "KBO_GCS_BUCKET"
	EnvGCSEndpoint     = "KBO_GCS_ENDPOINT"
	// EnvGCSCredentials holds the JSON key of a service account itself.
	EnvGCSCredentials = "KBO_GCS_CREDENTIALS"
	EnvSFTPHost       = "KBO_SFTP_HOST"
	EnvSFTPPort       = "KBO_SFTP_PORT"
	EnvSFTPPath       = "KBO_SFTP_PATH"
	EnvSFTPUser       = "KBO_SFTP_USER"
	EnvSFTPKnownHosts = "KBO_SFTP_KNOWN_HOSTS"
	EnvSFTPPassword   = "KBO_SFTP_PASSWORD"
	// EnvSFTPPrivateKey holds the private key itself.
	EnvSFTPPrivateKey = "KBO_SFTP_PRIVATE_KEY"
	EnvTLSCert        = "KBO_TLS_CERT"
	EnvTLSKey         = "KBO_TLS_KEY"
	EnvTokenKey       = "KBO_TOKEN_KEY"
	EnvReaderTokenKey = "KBO_READER_TOKEN_KEY"
	EnvListen         = "KBO_LISTEN"
	EnvAgeIdentities  = "KBO_AGE_IDENTITY_FILE"
	EnvAgeRecipients  = "KBO_AGE_RECIPIENTS_FILE"
	// EnvAgeReadPlain "false" makes the gateway refuse objects that are
	// not encrypted.
	EnvAgeReadPlain = "KBO_AGE_READ_UNENCRYPTED"
)

// Paths inside the pods kbo creates.
const (
	// VolumeMountPath is where a volume agent finds the claim.
	VolumeMountPath = "/data"
	// StorageMountPath is where a gateway finds an NFS export or a claim.
	StorageMountPath = "/storage"
	// GatewaySecretPath is where a gateway finds its key and certificate.
	GatewaySecretPath = "/etc/kbo/gateway"
	// EncryptionPath is where a gateway finds its age keys.
	EncryptionPath = "/etc/kbo/encryption"
	// CABundlePath is where a gateway finds extra CA certificates for S3.
	CABundlePath = "/etc/kbo/ca"
	// EtcdTLSPath is where the datastore agent finds etcd's certificates.
	EtcdTLSPath = "/etc/kbo/etcd"
	// ServerDataPath is where the datastore agent finds a k3s server's data.
	ServerDataPath = "/host/server"
	// WorkPath is the datastore agent's scratch directory.
	WorkPath = "/work"
)

// Keys of the Secrets kbo reads and writes.
const (
	SecretKeyAccessKeyID     = "accessKeyId"
	SecretKeySecretAccessKey = "secretAccessKey"
	SecretKeySessionToken    = "sessionToken"
	// Azure: a shared key or a SAS token.
	SecretKeyAzureAccountKey = "accountKey"
	SecretKeyAzureSASToken   = "sasToken"
	// GCS: the JSON key of a service account.
	SecretKeyGCSServiceAccountKey = "serviceAccountKey"
	// SFTP: a password, a private key or both.
	SecretKeySFTPPassword   = "password"
	SecretKeySFTPPrivateKey = "privateKey"
	SecretKeyTokenKey       = "token-key"
	SecretKeyReaderTokenKey = "reader-token-key"
	SecretKeyTLSCert        = "tls.crt"
	SecretKeyTLSKey         = "tls.key"
	SecretKeyCACert         = "ca.crt"
	SecretKeyAgeIdentity    = "identity"
	SecretKeyAgeRecipients  = "recipients"
)

// AnnotationConfigHash on a gateway's pod template changes whenever
// something the gateway depends on changes, which restarts it.
const AnnotationConfigHash = kbov1.GroupName + "/config-hash"

// nonRootID is the user and group of pods that need no particular one.
const nonRootID int64 = 65532

// Config is the operator's own configuration.
type Config struct {
	// Namespace the operator runs in. Gateways and the datastore, manifest
	// and restore agents run there; Secrets and claims that kbo objects
	// name are read from it.
	Namespace string
	// Image of the gateway and agent pods: the operator's own image.
	Image string
	// ImagePullPolicy of those pods.
	ImagePullPolicy corev1.PullPolicy
	// ImagePullSecrets are names of pull secrets of those pods. A volume
	// agent runs in the claim's namespace, where a secret of that name must
	// exist for it to be used.
	ImagePullSecrets []string
	// ManifestsServiceAccount may read every resource; RestoreServiceAccount
	// may write every resource. Both live in Namespace.
	ManifestsServiceAccount string
	RestoreServiceAccount   string
	// AgentResources and GatewayResources are the defaults of agent and
	// gateway containers.
	AgentResources   corev1.ResourceRequirements
	GatewayResources corev1.ResourceRequirements
	// AgentPriorityClassName is the default PriorityClass of agent pods;
	// empty for none.
	AgentPriorityClassName string
	// ChunkSize of artifacts in bytes; 0 leaves the agents' default.
	ChunkSize int64
	// Version of kbo.
	Version string
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

func (c *Config) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// DefaultAgentResources are the resources of an agent container when the
// operator is not configured otherwise.
func DefaultAgentResources() corev1.ResourceRequirements {
	return corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("50m"),
			corev1.ResourceMemory: resource.MustParse("64Mi"),
		},
		Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")},
	}
}

// DefaultGatewayResources are the resources of a gateway container when
// neither the operator nor the BackupStorage says otherwise. Every upload
// in progress buffers up to two 16 MiB parts.
func DefaultGatewayResources() corev1.ResourceRequirements {
	return corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("20m"),
			corev1.ResourceMemory: resource.MustParse("64Mi"),
		},
		Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")},
	}
}

// gatewayName returns the name of the Deployment, Service and Secret of a
// BackupStorage's gateway.
func gatewayName(storage string) string { return "kbo-gateway-" + storage }

// gatewayURL returns the address agents and the operator reach a gateway at.
func (c *Config) gatewayURL(storage string) string { return gatewayURLIn(c.Namespace, storage) }

// gatewayURLIn returns the address of a storage's gateway in the operator
// namespace.
func gatewayURLIn(namespace, storage string) string {
	return fmt.Sprintf("https://%s.%s.svc:%d", gatewayName(storage), namespace, gateway.DefaultPort)
}

// gatewayDNSNames returns the names a gateway's certificate is issued for.
func (c *Config) gatewayDNSNames(storage string) []string {
	name := gatewayName(storage)
	return []string{
		name + "." + c.Namespace + ".svc",
		name + "." + c.Namespace + ".svc.cluster.local",
		name + "." + c.Namespace,
		name,
	}
}

// shortHash returns the first n hex digits of the SHA-256 of the parts.
func shortHash(n int, parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:])[:n]
}

// jobName returns the name of the Job of one piece of work of an owner
// (a Backup or a Restore). It is the same at every reconcile, so a Job is
// found again by name, and short enough to be a label value.
func jobName(role string, ownerUID string, discriminator ...string) string {
	return "kbo-" + role + "-" + shortHash(10, append([]string{ownerUID}, discriminator...)...)
}

// commonLabels are on every object kbo creates.
func commonLabels(role string) map[string]string {
	return map[string]string{
		kbov1.LabelManagedBy:     kbov1.ManagedByValue,
		kbov1.LabelComponent:     role,
		"app.kubernetes.io/name": "kbo",
	}
}
