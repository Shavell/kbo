package controller

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"strconv"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
	"github.com/Shavell/kbo/internal/gateway"
	"github.com/Shavell/kbo/internal/store/azure"
	"github.com/Shavell/kbo/internal/store/crypt"
	"github.com/Shavell/kbo/internal/store/gcs"
	"github.com/Shavell/kbo/internal/store/sftp"
)

const (
	// notReadyRequeue is how soon a storage that is not ready is looked at again.
	notReadyRequeue = 15 * time.Second
	// readyRequeue is how often a ready storage's probe result is refreshed.
	readyRequeue = 2 * time.Minute
)

// Reasons of the Ready condition of a BackupStorage.
const (
	ReasonReady          = "Ready"
	ReasonSecretNotFound = "SecretNotFound"
	ReasonSecretInvalid  = "SecretInvalid"
	ReasonClaimNotFound  = "ClaimNotFound"
	// ReasonKnownHostsInvalid: spec.sftp.knownHosts cannot be read or
	// holds no key for the server.
	ReasonKnownHostsInvalid = "KnownHostsInvalid"
	ReasonGatewayPending    = "GatewayNotReady"
	ReasonStorageFailed     = "StorageUnavailable"
	// ReasonEncryptionKeyMissing: the last scan found encrypted backups,
	// and the storage has no spec.encryption to read them with.
	ReasonEncryptionKeyMissing = "EncryptionKeyMissing"
)

// StorageReconciler reconciles BackupStorage objects: it runs a storage
// gateway for each, reports whether the storage can be used and imports the
// backups found in it (docs/design.md §6.1).
type StorageReconciler struct {
	client.Client
	// Reader reads from the API server what the operator does not cache.
	Reader   client.Reader
	Scheme   *runtime.Scheme
	Recorder events.EventRecorder
	Config   *Config
	// Open opens a storage's gateway; nil uses the real one.
	Open gatewayOpener
	// StatusAt asks the gateway pod at address ("host:port") for the
	// result of its last probe; nil asks the real one.
	StatusAt func(ctx context.Context, storage, address string) (gateway.Readiness, error)
}

// problem is why a storage cannot be used yet.
type problem struct {
	Reason  string
	Message string
}

// +kubebuilder:rbac:groups=kbo.kubebench.io,resources=backupstorages;backups;backupschedules;restores,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=kbo.kubebench.io,resources=backupstorages/status;backups/status;backupschedules/status;restores/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=kbo.kubebench.io,resources=backupstorages/finalizers;backups/finalizers;backupschedules/finalizers;restores/finalizers,verbs=update

// Reconcile brings one BackupStorage to its desired state.
func (r *StorageReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var storage kbov1.BackupStorage
	if err := r.Get(ctx, req.NamespacedName, &storage); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !storage.DeletionTimestamp.IsZero() {
		return r.finalize(ctx, &storage)
	}
	if err := patchFinalizer(ctx, r.Client, &storage, true); err != nil {
		return ctrl.Result{}, fmt.Errorf("add finalizer: %w", err)
	}

	before := storage.Status.DeepCopy()
	status := &storage.Status
	if before.ObservedGeneration != storage.Generation {
		// Another prefix, bucket or key may show other backups: scan
		// again as soon as the storage is ready.
		status.LastSyncTime = nil
	}
	status.ObservedGeneration = storage.Generation
	status.Type = storage.Spec.Type()
	status.Encrypted = storage.Spec.Encryption != nil
	status.Target = storageTarget(&storage.Spec)
	status.GatewayURL = r.Config.gatewayURL(storage.Name)

	trouble, update, err := r.ensure(ctx, &storage)
	if err != nil {
		return ctrl.Result{}, err
	}
	if trouble == nil {
		if trouble, err = r.observe(ctx, &storage); err != nil {
			return ctrl.Result{}, err
		}
	}
	now := metav1.NewTime(r.Config.now())
	previous := meta.FindStatusCondition(before.Conditions, kbov1.ConditionReady)
	held := update != nil && update.Held
	scanFailed := false
	if trouble == nil {
		status.LastProbeTime = &now
		// A gateway whose update waits may still read another prefix,
		// bucket or key than the spec names: the scan waits for the update.
		trouble, scanFailed = r.sync(ctx, &storage, previous, now, !held)
	}
	if update != nil {
		r.recordGatewayUpdate(&storage, before, update, now)
	}
	condition := metav1.Condition{Type: kbov1.ConditionReady, ObservedGeneration: storage.Generation, LastTransitionTime: now}
	if trouble == nil {
		status.Phase, status.Message = kbov1.BackupStorageReady, ""
		if held {
			status.Message = update.message()
		}
		condition.Status, condition.Reason, condition.Message = metav1.ConditionTrue, ReasonReady, "The storage answered the last probe"
	} else {
		status.Phase = kbov1.BackupStorageUnavailable
		if trouble.Reason == ReasonGatewayPending && before.Phase == "" {
			status.Phase = kbov1.BackupStoragePending
		}
		status.Message = trouble.Message
		condition.Status, condition.Reason, condition.Message = metav1.ConditionFalse, trouble.Reason, trouble.Message
	}
	meta.SetStatusCondition(&status.Conditions, condition)

	// A Normal Event when the storage becomes ready; a Warning when it
	// stops being ready, and when it has a problem of its own that it did
	// not have at the last look, also before it was ever ready. A gateway
	// that is starting is no problem of its own.
	wasReady := before.Phase == kbov1.BackupStorageReady
	switch {
	case trouble == nil && !wasReady:
		r.Recorder.Eventf(&storage, nil, corev1.EventTypeNormal, ReasonReady, "Probe", "The storage %s is ready", status.Target)
	case trouble == nil:
	case wasReady,
		trouble.Reason != ReasonGatewayPending && (previous == nil || previous.Reason != trouble.Reason):
		r.Recorder.Eventf(&storage, nil, corev1.EventTypeWarning, trouble.Reason, "Probe", "%s", trouble.Message)
	}
	if err := r.Status().Update(ctx, &storage); err != nil {
		if apierrors.IsConflict(err) {
			return ctrl.Result{RequeueAfter: time.Second}, nil
		}
		return ctrl.Result{}, fmt.Errorf("update status: %w", err)
	}
	switch {
	case held:
		return ctrl.Result{RequeueAfter: holdRequeue}, nil
	case trouble != nil || scanFailed:
		return ctrl.Result{RequeueAfter: notReadyRequeue}, nil
	}
	return ctrl.Result{RequeueAfter: readyRequeue}, nil
}

// sync scans a storage that answers its probe for backups to import when
// a scan is due and scan allows it. It returns the problem the last scan
// found: encrypted backups that the storage, without spec.encryption,
// cannot read. Its gateway then hands out their ciphertext, and nothing of
// them could be imported or restored. failed reports a scan that was due
// and failed; it is tried again soon.
func (r *StorageReconciler) sync(ctx context.Context, storage *kbov1.BackupStorage, previous *metav1.Condition, now metav1.Time, scan bool) (trouble *problem, failed bool) {
	status := &storage.Status
	due := status.LastSyncTime == nil ||
		// Back from another problem (a gateway that restarted, a storage
		// that was down): the finding of the last scan was not kept.
		(previous != nil && previous.Reason != ReasonReady && previous.Reason != ReasonEncryptionKeyMissing)
	if every := storage.Spec.SyncEvery(); scan && every > 0 && (due || now.Sub(status.LastSyncTime.Time) >= every) {
		encrypted, err := r.importBackups(ctx, storage)
		if err == nil {
			status.LastSyncTime = &now
			if encrypted == 0 {
				return nil, false
			}
			return &problem{ReasonEncryptionKeyMissing, fmt.Sprintf("The storage holds encrypted backups (%d found), "+
				"but this BackupStorage has no key: set spec.encryption with the key that encrypted them", encrypted)}, false
		}
		// The storage is usable; the scan is retried soon.
		logf.FromContext(ctx).Error(err, "scan of the storage failed")
		failed = true
	}
	// Between two scans the last one's finding stands. A changed spec
	// (spec.encryption set) clears LastSyncTime, and with it the finding.
	if previous != nil && previous.Reason == ReasonEncryptionKeyMissing && status.LastSyncTime != nil {
		return &problem{previous.Reason, previous.Message}, failed
	}
	return nil, failed
}

// ensure creates or updates everything a storage's gateway consists of,
// and returns what became of the gateway's pod template. A problem with
// what the spec refers to is returned as a problem, not as an error:
// retrying does not help until someone fixes the reference.
func (r *StorageReconciler) ensure(ctx context.Context, storage *kbov1.BackupStorage) (*problem, *gatewayUpdate, error) {
	cfg := r.Config
	hashParts := []string{specHash(&storage.Spec)}

	if enc := storage.Spec.Encryption; enc != nil {
		var keys corev1.Secret
		err := r.Get(ctx, types.NamespacedName{Namespace: cfg.Namespace, Name: enc.SecretRef.Name}, &keys)
		if apierrors.IsNotFound(err) {
			return &problem{ReasonSecretNotFound, fmt.Sprintf("Secret %s/%s with the encryption keys does not exist", cfg.Namespace, enc.SecretRef.Name)}, nil, nil
		} else if err != nil {
			return nil, nil, err
		}
		if _, err := crypt.ParseKeys(string(keys.Data[SecretKeyAgeIdentity]), string(keys.Data[SecretKeyAgeRecipients])); err != nil ||
			len(keys.Data[SecretKeyAgeIdentity]) == 0 {
			reason := fmt.Sprintf("has no key %q", SecretKeyAgeIdentity)
			if err != nil {
				reason = err.Error()
			}
			return &problem{ReasonSecretInvalid, fmt.Sprintf("Secret %s/%s with the encryption keys: %s", cfg.Namespace, enc.SecretRef.Name, reason)}, nil, nil
		}
		hashParts = append(hashParts, keys.ResourceVersion)
	}

	switch {
	case storage.Spec.S3 != nil:
		s3 := storage.Spec.S3
		var credentials corev1.Secret
		err := r.Get(ctx, types.NamespacedName{Namespace: cfg.Namespace, Name: s3.CredentialsSecretRef.Name}, &credentials)
		if apierrors.IsNotFound(err) {
			return &problem{ReasonSecretNotFound, fmt.Sprintf("Secret %s/%s with the S3 credentials does not exist", cfg.Namespace, s3.CredentialsSecretRef.Name)}, nil, nil
		} else if err != nil {
			return nil, nil, err
		}
		for _, key := range []string{SecretKeyAccessKeyID, SecretKeySecretAccessKey} {
			if len(credentials.Data[key]) == 0 {
				return &problem{ReasonSecretInvalid, fmt.Sprintf("Secret %s/%s has no key %q", cfg.Namespace, credentials.Name, key)}, nil, nil
			}
		}
		hashParts = append(hashParts, credentials.ResourceVersion)
		if ref := s3.CABundleSecretRef; ref != nil {
			var bundle corev1.Secret
			err := r.Get(ctx, types.NamespacedName{Namespace: cfg.Namespace, Name: ref.Name}, &bundle)
			if apierrors.IsNotFound(err) {
				return &problem{ReasonSecretNotFound, fmt.Sprintf("Secret %s/%s with the CA bundle does not exist", cfg.Namespace, ref.Name)}, nil, nil
			} else if err != nil {
				return nil, nil, err
			}
			if len(bundle.Data[ref.Key]) == 0 {
				return &problem{ReasonSecretInvalid, fmt.Sprintf("Secret %s/%s has no key %q", cfg.Namespace, ref.Name, ref.Key)}, nil, nil
			}
			hashParts = append(hashParts, bundle.ResourceVersion)
		}
	case storage.Spec.Azure != nil:
		credentials, trouble, err := r.credentials(ctx, storage.Spec.Azure.CredentialsSecretRef.Name, "Azure credentials")
		if trouble != nil || err != nil {
			return trouble, nil, err
		}
		key, sas := len(credentials.Data[SecretKeyAzureAccountKey]) > 0, len(credentials.Data[SecretKeyAzureSASToken]) > 0
		if key == sas {
			return &problem{ReasonSecretInvalid, fmt.Sprintf("Secret %s/%s must have exactly one of the keys %q and %q",
				cfg.Namespace, credentials.Name, SecretKeyAzureAccountKey, SecretKeyAzureSASToken)}, nil, nil
		}
		if sas {
			if _, err := azure.ParseSASToken(string(credentials.Data[SecretKeyAzureSASToken])); err != nil {
				return &problem{ReasonSecretInvalid, fmt.Sprintf("Secret %s/%s: %v", cfg.Namespace, credentials.Name, err)}, nil, nil
			}
		}
		hashParts = append(hashParts, credentials.ResourceVersion)
	case storage.Spec.GCS != nil:
		credentials, trouble, err := r.credentials(ctx, storage.Spec.GCS.CredentialsSecretRef.Name, "GCS credentials")
		if trouble != nil || err != nil {
			return trouble, nil, err
		}
		data := credentials.Data[SecretKeyGCSServiceAccountKey]
		if len(data) == 0 {
			return &problem{ReasonSecretInvalid, fmt.Sprintf("Secret %s/%s has no key %q", cfg.Namespace, credentials.Name, SecretKeyGCSServiceAccountKey)}, nil, nil
		}
		if _, err := gcs.ParseServiceAccountKey(data); err != nil {
			return &problem{ReasonSecretInvalid, fmt.Sprintf("Secret %s/%s: %v", cfg.Namespace, credentials.Name, err)}, nil, nil
		}
		hashParts = append(hashParts, credentials.ResourceVersion)
	case storage.Spec.SFTP != nil:
		spec := storage.Spec.SFTP
		if trouble := knownHostsProblem(spec); trouble != nil {
			return trouble, nil, nil
		}
		credentials, trouble, err := r.credentials(ctx, spec.CredentialsSecretRef.Name, "SFTP credentials")
		if trouble != nil || err != nil {
			return trouble, nil, err
		}
		password, privateKey := credentials.Data[SecretKeySFTPPassword], credentials.Data[SecretKeySFTPPrivateKey]
		if len(password) == 0 && len(privateKey) == 0 {
			return &problem{ReasonSecretInvalid, fmt.Sprintf("Secret %s/%s has neither the key %q nor the key %q",
				cfg.Namespace, credentials.Name, SecretKeySFTPPassword, SecretKeySFTPPrivateKey)}, nil, nil
		}
		if len(privateKey) > 0 {
			if _, err := sftp.ParsePrivateKey(privateKey); err != nil {
				return &problem{ReasonSecretInvalid, fmt.Sprintf("Secret %s/%s: %v", cfg.Namespace, credentials.Name, err)}, nil, nil
			}
		}
		hashParts = append(hashParts, credentials.ResourceVersion)
	case storage.Spec.PVC != nil:
		var claim corev1.PersistentVolumeClaim
		err := r.Get(ctx, types.NamespacedName{Namespace: cfg.Namespace, Name: storage.Spec.PVC.ClaimName}, &claim)
		if apierrors.IsNotFound(err) {
			return &problem{ReasonClaimNotFound, fmt.Sprintf("PersistentVolumeClaim %s/%s does not exist", cfg.Namespace, storage.Spec.PVC.ClaimName)}, nil, nil
		} else if err != nil {
			return nil, nil, err
		}
	case storage.Spec.NFS != nil:
		pv, pvc := cfg.nfsVolume(storage)
		if err := apply(ctx, r.Client, r.Reader, r.Scheme, storage, pv, applyOptions{CreateOnly: true}); err != nil {
			return nil, nil, err
		}
		if err := apply(ctx, r.Client, r.Client, r.Scheme, storage, pvc, applyOptions{CreateOnly: true}); err != nil {
			return nil, nil, err
		}
	}
	if err := r.removeStaleVolumes(ctx, storage); err != nil {
		return nil, nil, err
	}

	// A new pod template of a gateway that serves runs waits for them
	// (storage_hold.go); so does the renewal of its certificate.
	var current *appsv1.Deployment
	var existing appsv1.Deployment
	err := r.Get(ctx, types.NamespacedName{Namespace: cfg.Namespace, Name: gatewayName(storage.Name)}, &existing)
	switch {
	case err == nil:
		current = &existing
	case !apierrors.IsNotFound(err):
		return nil, nil, err
	}
	update, err := r.gatewayUse(ctx, storage, current)
	if err != nil {
		return nil, nil, err
	}
	now := cfg.now()
	secretHash, renewal, err := r.ensureSecret(ctx, storage, update.mayWait(now))
	if err != nil {
		return nil, nil, err
	}
	hashParts = append(hashParts, secretHash)

	deployment := cfg.gatewayDeployment(storage, shortHash(16, hashParts...))
	holdTemplate(update, current, deployment, renewal, now)
	if err := apply(ctx, r.Client, r.Client, r.Scheme, storage, deployment, applyOptions{}); err != nil {
		return nil, nil, err
	}
	service := cfg.gatewayService(storage)
	preserveAddress := func(existing, desired client.Object) {
		have, want := existing.(*corev1.Service), desired.(*corev1.Service)
		want.Spec.ClusterIP, want.Spec.ClusterIPs = have.Spec.ClusterIP, have.Spec.ClusterIPs
	}
	if err := apply(ctx, r.Client, r.Client, r.Scheme, storage, service, applyOptions{Preserve: preserveAddress}); err != nil {
		return nil, nil, err
	}
	return nil, update, nil
}

// knownHostsProblem checks that spec.sftp.knownHosts can be read and holds
// a key for the server.
func knownHostsProblem(spec *kbov1.SFTPStorageSpec) *problem {
	known, err := sftp.ParseKnownHosts(spec.KnownHosts)
	if err == nil {
		_, err = known.HostKeyAlgorithms(sftp.Address(spec.Host, int(spec.PortOrDefault())))
	}
	if err != nil {
		return &problem{ReasonKnownHostsInvalid, "spec.sftp.knownHosts: " + err.Error()}
	}
	return nil
}

// credentials reads the credentials Secret of a storage; what names it in
// the problem when it does not exist.
func (r *StorageReconciler) credentials(ctx context.Context, name, what string) (*corev1.Secret, *problem, error) {
	var secret corev1.Secret
	err := r.Get(ctx, types.NamespacedName{Namespace: r.Config.Namespace, Name: name}, &secret)
	if apierrors.IsNotFound(err) {
		return nil, &problem{ReasonSecretNotFound, fmt.Sprintf("Secret %s/%s with the %s does not exist", r.Config.Namespace, name, what)}, nil
	}
	if err != nil {
		return nil, nil, err
	}
	return &secret, nil, nil
}

// ensureSecret keeps the gateway's Secret (signing key and certificate) and
// returns a hash of its content and what became of the certificate. With
// deferRenewal, a certificate that is due for renewal but still valid for
// longer than certificateKeepFor stays: the gateway that serves the runs
// of the storage serves it.
func (r *StorageReconciler) ensureSecret(ctx context.Context, storage *kbov1.BackupStorage, deferRenewal bool) (string, certificateRenewal, error) {
	cfg := r.Config
	key := types.NamespacedName{Namespace: cfg.Namespace, Name: gatewayName(storage.Name)}
	var secret corev1.Secret
	err := r.Get(ctx, key, &secret)
	exists := err == nil
	if err != nil && !apierrors.IsNotFound(err) {
		return "", certificateCurrent, err
	}
	names, now := cfg.gatewayDNSNames(storage.Name), cfg.now()
	renewBefore := certificateRenewBefore
	if deferRenewal {
		renewBefore = certificateKeepFor
	}
	data, changed, err := gatewaySecretData(secret.Data, names, now, renewBefore)
	if err != nil {
		return "", certificateCurrent, err
	}
	renewal := certificateCurrent
	switch {
	case exists && !bytes.Equal(data[SecretKeyTLSCert], secret.Data[SecretKeyTLSCert]):
		renewal = certificateReplaced
	case !certificateUsable(data[SecretKeyTLSCert], data[SecretKeyTLSKey], names, now, certificateRenewBefore):
		renewal = certificateDeferred
	}
	hash := shortHash(16, string(data[SecretKeyTokenKey]), string(data[SecretKeyReaderTokenKey]), string(data[SecretKeyTLSCert]))
	if err := r.ensureReadAccess(ctx, storage.Name, data); err != nil {
		return "", renewal, err
	}
	if exists && !changed {
		return hash, renewal, nil
	}
	desired := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace, Labels: gatewayLabels(storage.Name)},
		Type:       corev1.SecretTypeOpaque,
		Data:       data,
	}
	if err := controllerutil.SetControllerReference(storage, desired, r.Scheme); err != nil {
		return "", renewal, err
	}
	if !exists {
		if err := r.Create(ctx, desired); err != nil {
			return "", renewal, fmt.Errorf("create gateway secret: %w", err)
		}
		return hash, renewal, nil
	}
	desired.ResourceVersion = secret.ResourceVersion
	if err := r.Update(ctx, desired); err != nil {
		return "", renewal, fmt.Errorf("update gateway secret: %w", err)
	}
	return hash, renewal, nil
}

// removeStaleVolumes deletes the volume pairs of earlier NFS settings of
// the storage: the export or the mount options changed, or the storage is
// no longer an NFS storage.
func (r *StorageReconciler) removeStaleVolumes(ctx context.Context, storage *kbov1.BackupStorage) error {
	current := ""
	if storage.Spec.NFS != nil {
		current = nfsVolumeName(storage)
	}
	selector := client.MatchingLabels(gatewaySelector(storage.Name))
	var claims corev1.PersistentVolumeClaimList
	if err := r.List(ctx, &claims, client.InNamespace(r.Config.Namespace), selector); err != nil {
		return err
	}
	for i := range claims.Items {
		if claims.Items[i].Name != current {
			if err := r.Delete(ctx, &claims.Items[i]); client.IgnoreNotFound(err) != nil {
				return err
			}
		}
	}
	var volumes corev1.PersistentVolumeList
	if err := r.Reader.List(ctx, &volumes, selector); err != nil {
		return err
	}
	for i := range volumes.Items {
		if volumes.Items[i].Name != current {
			if err := r.Delete(ctx, &volumes.Items[i]); client.IgnoreNotFound(err) != nil {
				return err
			}
		}
	}
	return nil
}

// observe reports whether the gateway runs and its storage answers, and if
// not, the most specific reason the cluster or the gateway gives.
func (r *StorageReconciler) observe(ctx context.Context, storage *kbov1.BackupStorage) (*problem, error) {
	var deployment appsv1.Deployment
	key := types.NamespacedName{Namespace: r.Config.Namespace, Name: gatewayName(storage.Name)}
	if err := r.Get(ctx, key, &deployment); err != nil {
		if apierrors.IsNotFound(err) {
			return &problem{ReasonGatewayPending, "The storage gateway is being created"}, nil
		}
		return nil, err
	}
	rolledOut := deployment.Status.ObservedGeneration >= deployment.Generation &&
		deployment.Status.UpdatedReplicas >= 1 && deployment.Status.UnavailableReplicas == 0

	var pods corev1.PodList
	if err := r.Reader.List(ctx, &pods, client.InNamespace(r.Config.Namespace), client.MatchingLabels(gatewaySelector(storage.Name))); err != nil {
		return nil, err
	}
	// The gateway knows best why its storage fails; ask it whenever it
	// runs. The storage is ready when its gateway answers through the
	// Service, as agents reach it. A gateway whose probe fails is not
	// ready and its Service leads nowhere: its pod is asked at its own
	// address for the probe's error.
	if pod := servingPod(pods.Items); pod != nil {
		readiness, err := r.serviceStatus(ctx, storage.Name)
		if err != nil {
			probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			readiness, err = r.statusAt(probeCtx, storage.Name, net.JoinHostPort(pod.Status.PodIP, strconv.Itoa(gateway.DefaultPort)))
			cancel()
			// A ready pod that the Service does not lead to yet is
			// still starting.
			readiness.Ready = false
		}
		switch {
		case err != nil, readiness.Checked.IsZero():
			// Not answering yet, or its first probe still runs.
		case readiness.Ready && rolledOut:
			return nil, nil
		case readiness.Message != "":
			return &problem{ReasonStorageFailed, "The storage cannot be used: " + readiness.Message}, nil
		}
	}

	for i := range pods.Items {
		pod := &pods.Items[i]
		if reason := waitingReason(pod); reason != "" {
			return &problem{ReasonGatewayPending, "The storage gateway does not start: " + reason}, nil
		}
		if pod.Status.Phase == corev1.PodPending {
			warning, err := podWarning(ctx, r.Reader, pod)
			if err != nil {
				return nil, err
			}
			if warning != "" {
				return &problem{ReasonGatewayPending, "The storage gateway does not start: " + warning}, nil
			}
		}
	}
	return &problem{ReasonGatewayPending, "The storage gateway is starting"}, nil
}

func (r *StorageReconciler) open(ctx context.Context, storage string) (gatewayClient, error) {
	return openGateway(ctx, r.Open, r.Config, r.Client, storage)
}

// serviceStatus asks the gateway for the result of its last probe through
// its Service, the way agents reach it.
func (r *StorageReconciler) serviceStatus(ctx context.Context, storage string) (gateway.Readiness, error) {
	gw, err := r.open(ctx, storage)
	if err != nil {
		return gateway.Readiness{}, err
	}
	defer gw.Close()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return gw.Status(ctx)
}

// statusAt asks the gateway pod at address for the result of its last
// probe. The certificate is checked against the Service's name, which it
// is issued for, and the token is the operator's own: /v1/status answers
// only that.
func (r *StorageReconciler) statusAt(ctx context.Context, storage, address string) (gateway.Readiness, error) {
	if r.StatusAt != nil {
		return r.StatusAt(ctx, storage, address)
	}
	access, err := r.Config.loadAccess(ctx, r.Client, storage)
	if err != nil {
		return gateway.Readiness{}, err
	}
	gw, err := access.admin(r.Config.now(), gateway.DialAddress(address))
	if err != nil {
		return gateway.Readiness{}, err
	}
	defer gw.Close()
	return gw.Status(ctx)
}

// servingPod returns the gateway pod that runs and has an address, the
// newest when there are several (a Deployment being replaced); nil when
// none does.
func servingPod(pods []corev1.Pod) *corev1.Pod {
	var newest *corev1.Pod
	for i := range pods {
		pod := &pods[i]
		if pod.Status.Phase != corev1.PodRunning || pod.Status.PodIP == "" || !pod.DeletionTimestamp.IsZero() {
			continue
		}
		if newest == nil || newest.CreationTimestamp.Before(&pod.CreationTimestamp) {
			newest = pod
		}
	}
	return newest
}

// finalize removes the Backup objects of a storage that is being deleted.
// The data stays where it is: deleting a BackupStorage only disconnects it.
func (r *StorageReconciler) finalize(ctx context.Context, storage *kbov1.BackupStorage) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(storage, kbov1.Finalizer) {
		return ctrl.Result{}, nil
	}
	var backups kbov1.BackupList
	if err := r.List(ctx, &backups); err != nil {
		return ctrl.Result{}, err
	}
	remaining := 0
	for i := range backups.Items {
		backup := &backups.Items[i]
		if backup.Spec.StorageRef.Name != storage.Name {
			continue
		}
		remaining++
		if backup.DeletionTimestamp.IsZero() {
			if err := r.Delete(ctx, backup); client.IgnoreNotFound(err) != nil {
				return ctrl.Result{}, err
			}
		}
	}
	if remaining > 0 {
		return ctrl.Result{RequeueAfter: 2 * time.Second}, nil
	}
	if err := r.removeReadAccess(ctx, storage.Name); err != nil {
		return ctrl.Result{}, err
	}
	if err := patchFinalizer(ctx, r.Client, storage, false); err != nil {
		return ctrl.Result{}, fmt.Errorf("remove finalizer: %w", err)
	}
	return ctrl.Result{}, nil
}

// SetupWithManager registers the reconciler.
func (r *StorageReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("backupstorage").
		For(&kbov1.BackupStorage{}).
		Owns(&appsv1.Deployment{}).
		Owns(&corev1.Service{}).
		Owns(&corev1.PersistentVolumeClaim{}).
		// Secrets: the gateway's own (owned) and the ones a storage names.
		Watches(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(r.storagesOfSecret)).
		Complete(r)
}

// storagesOfSecret maps a Secret of the operator namespace to the storages
// that use it: as their gateway's Secret, their credentials or CA bundle,
// or the read access Secret that every storage has entries in.
func (r *StorageReconciler) storagesOfSecret(ctx context.Context, obj client.Object) []reconcile.Request {
	if obj.GetNamespace() != r.Config.Namespace {
		return nil
	}
	var storages kbov1.BackupStorageList
	if err := r.List(ctx, &storages); err != nil {
		return nil
	}
	var requests []reconcile.Request
	for i := range storages.Items {
		s := &storages.Items[i]
		uses := obj.GetName() == gatewayName(s.Name) || obj.GetName() == ReadAccessSecret ||
			(s.Spec.Encryption != nil && s.Spec.Encryption.SecretRef.Name == obj.GetName())
		if s3 := s.Spec.S3; s3 != nil {
			uses = uses || s3.CredentialsSecretRef.Name == obj.GetName() ||
				(s3.CABundleSecretRef != nil && s3.CABundleSecretRef.Name == obj.GetName())
		}
		if uses {
			requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{Name: s.Name}})
		}
	}
	return requests
}
