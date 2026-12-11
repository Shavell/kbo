package controller

import (
	"encoding/json"
	"fmt"
	"net"
	"strconv"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
	"github.com/Shavell/kbo/internal/gateway"
)

const (
	gatewayContainer   = "gateway"
	gatewayPortName    = "https"
	storageVolumeName  = "storage"
	gatewaySecretMount = "gateway"
	caBundleMount      = "ca-bundle"
	// nfsCapacity is the nominal size of the PersistentVolume of an NFS
	// storage. Nothing enforces it.
	nfsCapacity = "1Gi"
)

// gatewayLabels are the labels of every object of a storage's gateway.
func gatewayLabels(storage string) map[string]string {
	labels := commonLabels(RoleGateway)
	labels[kbov1.LabelStorage] = storage
	return labels
}

// gatewaySelector selects the pods of a storage's gateway.
func gatewaySelector(storage string) map[string]string {
	return map[string]string{
		kbov1.LabelManagedBy: kbov1.ManagedByValue,
		kbov1.LabelComponent: RoleGateway,
		kbov1.LabelStorage:   storage,
	}
}

// storageTarget returns the display form of a storage's destination.
func storageTarget(spec *kbov1.BackupStorageSpec) string {
	var target string
	switch {
	case spec.S3 != nil:
		target = "s3://" + spec.S3.Bucket
	case spec.NFS != nil:
		target = "nfs://" + spec.NFS.Server + spec.NFS.Path
	case spec.PVC != nil:
		target = "pvc://" + spec.PVC.ClaimName
	case spec.Azure != nil:
		target = "azure://" + spec.Azure.Account + "/" + spec.Azure.Container
	case spec.GCS != nil:
		target = "gs://" + spec.GCS.Bucket
	case spec.SFTP != nil:
		sftp := spec.SFTP
		dir := sftp.Path
		if !strings.HasPrefix(dir, "/") {
			dir = "/~/" + dir // relative to the login directory
		}
		target = fmt.Sprintf("sftp://%s@%s%s", sftp.Username, net.JoinHostPort(sftp.Host, strconv.Itoa(int(sftp.PortOrDefault()))), dir)
	}
	if spec.Prefix != "" {
		target = strings.TrimSuffix(target, "/") + "/" + spec.Prefix
	}
	return target
}

// nfsVolumeName returns the name of the PersistentVolume and of the claim
// that mount an NFS storage. It changes with the export or the mount
// options: a PersistentVolume's source cannot be edited.
func nfsVolumeName(storage *kbov1.BackupStorage) string {
	nfs := storage.Spec.NFS
	return gatewayName(storage.Name) + "-" + shortHash(8, nfs.Server, nfs.Path, strings.Join(nfs.MountOptions, ","))
}

// nfsVolume returns the PersistentVolume and the claim bound to it through
// which the kubelet mounts an NFS storage into the gateway. A volume, not
// an inline nfs source, because only a volume carries mount options.
func (c *Config) nfsVolume(storage *kbov1.BackupStorage) (*corev1.PersistentVolume, *corev1.PersistentVolumeClaim) {
	name := nfsVolumeName(storage)
	labels := gatewayLabels(storage.Name)
	capacity := corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(nfsCapacity)}
	modes := []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany}
	pv := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels},
		Spec: corev1.PersistentVolumeSpec{
			Capacity:                      capacity,
			AccessModes:                   modes,
			PersistentVolumeReclaimPolicy: corev1.PersistentVolumeReclaimRetain,
			StorageClassName:              "",
			MountOptions:                  storage.Spec.NFS.MountOptions,
			PersistentVolumeSource: corev1.PersistentVolumeSource{
				NFS: &corev1.NFSVolumeSource{Server: storage.Spec.NFS.Server, Path: storage.Spec.NFS.Path},
			},
			ClaimRef: &corev1.ObjectReference{
				APIVersion: "v1", Kind: "PersistentVolumeClaim", Namespace: c.Namespace, Name: name,
			},
		},
	}
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: c.Namespace, Labels: labels},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes:      modes,
			StorageClassName: new(""),
			VolumeName:       name,
			Resources:        corev1.VolumeResourceRequirements{Requests: capacity},
		},
	}
	return pv, pvc
}

// gatewayService returns the Service of a storage's gateway.
func (c *Config) gatewayService(storage *kbov1.BackupStorage) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: gatewayName(storage.Name), Namespace: c.Namespace, Labels: gatewayLabels(storage.Name)},
		Spec: corev1.ServiceSpec{
			Type:     corev1.ServiceTypeClusterIP,
			Selector: gatewaySelector(storage.Name),
			Ports: []corev1.ServicePort{{
				Name: gatewayPortName, Port: gateway.DefaultPort, TargetPort: intstr.FromString(gatewayPortName), Protocol: corev1.ProtocolTCP,
			}},
		},
	}
}

// gatewayDeployment returns the Deployment of a storage's gateway.
// configHash stands for everything outside the pod template that the
// gateway reads at start (the Secrets); it restarts the pod when it changes.
func (c *Config) gatewayDeployment(storage *kbov1.BackupStorage, configHash string) *appsv1.Deployment {
	spec := &storage.Spec
	name := gatewayName(storage.Name)
	labels := gatewayLabels(storage.Name)

	user, group := nonRootID, nonRootID
	if spec.Gateway.RunAsUser != nil {
		user = *spec.Gateway.RunAsUser
	}
	if spec.Gateway.RunAsGroup != nil {
		group = *spec.Gateway.RunAsGroup
	}
	fsGroup := group
	if spec.Gateway.FSGroup != nil {
		fsGroup = *spec.Gateway.FSGroup
	}
	resources := c.GatewayResources
	if spec.Gateway.Resources != nil {
		resources = *spec.Gateway.Resources
	}

	env := []corev1.EnvVar{
		{Name: EnvListen, Value: fmt.Sprintf(":%d", gateway.DefaultPort)},
		{Name: EnvTLSCert, Value: GatewaySecretPath + "/" + SecretKeyTLSCert},
		{Name: EnvTLSKey, Value: GatewaySecretPath + "/" + SecretKeyTLSKey},
		{Name: EnvTokenKey, Value: GatewaySecretPath + "/" + SecretKeyTokenKey},
		{Name: EnvReaderTokenKey, Value: GatewaySecretPath + "/" + SecretKeyReaderTokenKey},
		{Name: EnvStorePrefix, Value: spec.Prefix},
		{Name: EnvReadOnly, Value: strconv.FormatBool(spec.ReadOnly)},
	}
	if bandwidth := kbov1.BytesPerSecond(spec.Gateway.Bandwidth); bandwidth > 0 {
		env = append(env, corev1.EnvVar{Name: EnvBandwidth, Value: strconv.FormatInt(bandwidth, 10)})
	}
	volumes := []corev1.Volume{{
		Name: gatewaySecretMount,
		VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
			SecretName: name, DefaultMode: ptr.To[int32](0o440),
		}},
	}}
	mounts := []corev1.VolumeMount{{Name: gatewaySecretMount, MountPath: GatewaySecretPath, ReadOnly: true}}

	if enc := spec.Encryption; enc != nil {
		env = append(env,
			corev1.EnvVar{Name: EnvAgeIdentities, Value: EncryptionPath + "/" + SecretKeyAgeIdentity},
			corev1.EnvVar{Name: EnvAgeRecipients, Value: EncryptionPath + "/" + SecretKeyAgeRecipients},
			corev1.EnvVar{Name: EnvAgeReadPlain, Value: strconv.FormatBool(enc.ReadsUnencrypted())},
		)
		volumes = append(volumes, corev1.Volume{Name: "encryption", VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{
				SecretName: enc.SecretRef.Name,
				Items: []corev1.KeyToPath{
					{Key: SecretKeyAgeIdentity, Path: SecretKeyAgeIdentity},
					{Key: SecretKeyAgeRecipients, Path: SecretKeyAgeRecipients},
				},
				// "recipients" may be missing; the controller checks the rest.
				Optional:    new(true),
				DefaultMode: ptr.To[int32](0o440),
			},
		}})
		mounts = append(mounts, corev1.VolumeMount{Name: "encryption", MountPath: EncryptionPath, ReadOnly: true})
	}

	// secretEnv reads one key of a credentials Secret into the environment.
	secretEnv := func(secret, env, key string, optional bool) corev1.EnvVar {
		return corev1.EnvVar{Name: env, ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: secret},
			Key:                  key,
			Optional:             new(optional),
		}}}
	}
	switch {
	case spec.Azure != nil:
		azure := spec.Azure
		secret := azure.CredentialsSecretRef.Name
		// The controller checked that exactly one of the keys is there.
		env = append(env,
			corev1.EnvVar{Name: EnvStoreType, Value: "azure"},
			corev1.EnvVar{Name: EnvAzureAccount, Value: azure.Account},
			corev1.EnvVar{Name: EnvAzureContainer, Value: azure.Container},
			corev1.EnvVar{Name: EnvAzureEndpoint, Value: azure.Endpoint},
			secretEnv(secret, EnvAzureKey, SecretKeyAzureAccountKey, true),
			secretEnv(secret, EnvAzureSASToken, SecretKeyAzureSASToken, true),
		)
	case spec.GCS != nil:
		gcs := spec.GCS
		env = append(env,
			corev1.EnvVar{Name: EnvStoreType, Value: "gcs"},
			corev1.EnvVar{Name: EnvGCSBucket, Value: gcs.Bucket},
			corev1.EnvVar{Name: EnvGCSEndpoint, Value: gcs.Endpoint},
			secretEnv(gcs.CredentialsSecretRef.Name, EnvGCSCredentials, SecretKeyGCSServiceAccountKey, false),
		)
	case spec.SFTP != nil:
		sftp := spec.SFTP
		secret := sftp.CredentialsSecretRef.Name
		env = append(env,
			corev1.EnvVar{Name: EnvStoreType, Value: "sftp"},
			corev1.EnvVar{Name: EnvSFTPHost, Value: sftp.Host},
			corev1.EnvVar{Name: EnvSFTPPort, Value: strconv.Itoa(int(sftp.PortOrDefault()))},
			corev1.EnvVar{Name: EnvSFTPPath, Value: sftp.Path},
			corev1.EnvVar{Name: EnvSFTPUser, Value: sftp.Username},
			corev1.EnvVar{Name: EnvSFTPKnownHosts, Value: sftp.KnownHosts},
			// The controller checked that at least one of them is there.
			secretEnv(secret, EnvSFTPPassword, SecretKeySFTPPassword, true),
			secretEnv(secret, EnvSFTPPrivateKey, SecretKeySFTPPrivateKey, true),
		)
	case spec.S3 != nil:
		s3 := spec.S3
		secret := s3.CredentialsSecretRef.Name
		env = append(env,
			corev1.EnvVar{Name: EnvStoreType, Value: "s3"},
			corev1.EnvVar{Name: EnvS3Endpoint, Value: s3.Endpoint},
			corev1.EnvVar{Name: EnvS3Bucket, Value: s3.Bucket},
			corev1.EnvVar{Name: EnvS3Region, Value: s3.Region},
			corev1.EnvVar{Name: EnvS3Addressing, Value: string(s3.AddressingStyle)},
			corev1.EnvVar{Name: EnvS3SkipTLSVerify, Value: strconv.FormatBool(s3.InsecureSkipTLSVerify)},
			secretEnv(secret, EnvS3AccessKey, SecretKeyAccessKeyID, false),
			secretEnv(secret, EnvS3SecretKey, SecretKeySecretAccessKey, false),
			secretEnv(secret, EnvS3SessionToken, SecretKeySessionToken, true),
		)
		if ref := s3.CABundleSecretRef; ref != nil {
			env = append(env, corev1.EnvVar{Name: EnvS3CAFile, Value: CABundlePath + "/" + SecretKeyCACert})
			volumes = append(volumes, corev1.Volume{Name: caBundleMount, VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{
					SecretName:  ref.Name,
					Items:       []corev1.KeyToPath{{Key: ref.Key, Path: SecretKeyCACert}},
					DefaultMode: ptr.To[int32](0o444),
				},
			}})
			mounts = append(mounts, corev1.VolumeMount{Name: caBundleMount, MountPath: CABundlePath, ReadOnly: true})
		}
	default:
		claim := ""
		if spec.NFS != nil {
			claim = nfsVolumeName(storage)
		} else if spec.PVC != nil {
			claim = spec.PVC.ClaimName
		}
		env = append(env,
			corev1.EnvVar{Name: EnvStoreType, Value: "fs"},
			corev1.EnvVar{Name: EnvFSRoot, Value: StorageMountPath},
		)
		volumes = append(volumes, corev1.Volume{Name: storageVolumeName, VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim},
		}})
		mounts = append(mounts, corev1.VolumeMount{Name: storageVolumeName, MountPath: StorageMountPath})
	}

	probe := func(path string, period int32) *corev1.Probe {
		return &corev1.Probe{
			ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{
				Path: path, Port: intstr.FromString(gatewayPortName), Scheme: corev1.URISchemeHTTPS,
			}},
			PeriodSeconds: period, TimeoutSeconds: 5, FailureThreshold: 3,
		}
	}
	pod := corev1.PodSpec{
		AutomountServiceAccountToken:  new(false),
		EnableServiceLinks:            new(false),
		TerminationGracePeriodSeconds: ptr.To[int64](60),
		NodeSelector:                  spec.Gateway.NodeSelector,
		Tolerations:                   spec.Gateway.Tolerations,
		Volumes:                       volumes,
		SecurityContext: &corev1.PodSecurityContext{
			RunAsUser:           new(user),
			RunAsGroup:          new(group),
			RunAsNonRoot:        new(true),
			FSGroup:             new(fsGroup),
			FSGroupChangePolicy: ptr.To(corev1.FSGroupChangeOnRootMismatch),
			SeccompProfile:      &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		},
		Containers: []corev1.Container{{
			Name:            gatewayContainer,
			Image:           c.Image,
			ImagePullPolicy: c.ImagePullPolicy,
			Args:            []string{"gateway"},
			Env:             env,
			Ports:           []corev1.ContainerPort{{Name: gatewayPortName, ContainerPort: gateway.DefaultPort, Protocol: corev1.ProtocolTCP}},
			VolumeMounts:    mounts,
			SecurityContext: restrictedContainer(),
			Resources:       resources,
			ReadinessProbe:  probe(gateway.PathReadyz, 10),
			LivenessProbe:   probe(gateway.PathHealthz, 20),
		}},
	}
	for _, secret := range c.ImagePullSecrets {
		pod.ImagePullSecrets = append(pod.ImagePullSecrets, corev1.LocalObjectReference{Name: secret})
	}
	template := corev1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{Labels: labels, Annotations: map[string]string{AnnotationConfigHash: configHash}},
		Spec:       pod,
	}
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: c.Namespace, Labels: labels,
			Annotations: map[string]string{AnnotationTemplateHash: templateHash(&template)},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To[int32](1),
			// One gateway at a time: a volume may be attachable to one node only.
			Strategy: appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType},
			Selector: &metav1.LabelSelector{MatchLabels: gatewaySelector(storage.Name)},
			Template: template,
		},
	}
}

// specHash returns a hash of a storage's spec, part of the config hash.
func specHash(spec *kbov1.BackupStorageSpec) string {
	data, _ := json.Marshal(spec)
	return shortHash(16, string(data))
}
