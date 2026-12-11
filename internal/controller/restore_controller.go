package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
	"github.com/Shavell/kbo/internal/agent"
	"github.com/Shavell/kbo/internal/artifact"
	"github.com/Shavell/kbo/internal/filter"
	"github.com/Shavell/kbo/internal/gateway"
	"github.com/Shavell/kbo/internal/layout"
	"github.com/Shavell/kbo/internal/store"
)

// Stages of the object restore, the values of status.manifests.stage and
// of the agent's stage argument.
const (
	StagePreVolumes  = "pre-volumes"
	StageVolumes     = "volumes"
	StagePostVolumes = "post-volumes"
	StageAll         = "all"
)

// systemNamespaces are restored only when a Restore names them.
var systemNamespaces = []string{metav1.NamespaceSystem, metav1.NamespacePublic, corev1.NamespaceNodeLease}

// RestoreReconciler reconciles Restore objects: objects that volumes need
// first, then volume data, then everything else (docs/design.md §6.4).
type RestoreReconciler struct {
	client.Client
	// Reader reads from the API server what the operator does not cache.
	Reader   client.Reader
	Scheme   *runtime.Scheme
	Recorder events.EventRecorder
	Config   *Config
	// Open opens a storage's gateway; nil uses the real one.
	Open gatewayOpener
}

// Reconcile moves one Restore forward.
func (r *RestoreReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var restore kbov1.Restore
	if err := r.Get(ctx, req.NamespacedName, &restore); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !restore.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil // its Jobs go with it through their owner reference
	}
	if restore.Status.Phase.Finished() {
		return ctrl.Result{}, removeRunJobs(ctx, r.Client, kbov1.LabelRestore, restore.Name)
	}
	before := restore.Status.DeepCopy()
	result, runErr := r.run(ctx, &restore)
	if !equality.Semantic.DeepEqual(before, &restore.Status) {
		if err := r.Status().Update(ctx, &restore); err != nil {
			if apierrors.IsConflict(err) {
				return ctrl.Result{RequeueAfter: time.Second}, nil
			}
			return ctrl.Result{}, errors.Join(runErr, fmt.Errorf("update status: %w", err))
		}
		r.announce(&restore, before.Phase)
	}
	return result, runErr
}

func (r *RestoreReconciler) announce(restore *kbov1.Restore, previous kbov1.RestorePhase) {
	phase := restore.Status.Phase
	if phase == previous {
		return
	}
	switch phase {
	case kbov1.RestoreInProgress:
		r.Recorder.Eventf(restore, nil, corev1.EventTypeNormal, "Started", "Restore", "Restore of backup %s started", restore.Spec.BackupRef.Name)
	case kbov1.RestoreCompleted:
		r.Recorder.Eventf(restore, nil, corev1.EventTypeNormal, ReasonCompleted, "Restore", "Restore of backup %s completed", restore.Spec.BackupRef.Name)
	case kbov1.RestorePartiallyFailed, kbov1.RestoreFailed:
		r.Recorder.Eventf(restore, nil, corev1.EventTypeWarning, string(phase), "Restore", "%s", firstNonEmpty(restore.Status.Message, "The restore failed"))
	}
}

func (r *RestoreReconciler) run(ctx context.Context, restore *kbov1.Restore) (ctrl.Result, error) {
	status := &restore.Status
	now := r.Config.now()
	status.ObservedGeneration = restore.Generation
	timeout := restore.Spec.TimeoutOrDefault()

	backup, wait, refuse, err := r.source(ctx, restore)
	if err != nil {
		return ctrl.Result{}, err
	}
	if status.Phase == "" || status.Phase == kbov1.RestorePending {
		if refuse == "" && wait != "" && now.Sub(restore.CreationTimestamp.Time) > timeout {
			refuse = "gave up after " + timeout.String() + ": " + wait
		}
		if refuse != "" {
			r.fail(restore, refuse)
			return ctrl.Result{}, nil
		}
		if wait != "" {
			status.Phase, status.Message = kbov1.RestorePending, wait
			status.Conditions = runConditions(restore.Generation, metav1.NewTime(now), false, false, false, "")
			return ctrl.Result{RequeueAfter: notReadyRequeue}, nil
		}
		if refuse := r.start(restore, backup); refuse != "" {
			r.fail(restore, refuse)
			return ctrl.Result{}, nil
		}
	}
	if backup == nil {
		// The Backup or its storage went away during the run.
		if now.After(status.StartTime.Add(timeout)) {
			r.fail(restore, firstNonEmpty(refuse, wait, "the backup went away during the run"))
			return ctrl.Result{}, nil
		}
		return ctrl.Result{RequeueAfter: notReadyRequeue}, nil
	}
	access, err := r.Config.loadAccess(ctx, r.Client, backup.Spec.StorageRef.Name)
	if err != nil {
		return ctrl.Result{}, err
	}
	timedOut := now.After(status.StartTime.Add(timeout))
	expires := status.StartTime.Add(timeout + tokenMargin)

	if err := r.stepManifests(ctx, restore, backup, access, expires, timedOut); err != nil {
		return ctrl.Result{}, err
	}
	if m := status.Manifests; m == nil || m.Stage == StageVolumes || m.Phase.Finished() {
		if err := r.stepVolumes(ctx, restore, backup, access, expires, timedOut); err != nil {
			return ctrl.Result{}, err
		}
	}
	if (status.Manifests != nil && !status.Manifests.Phase.Finished()) || (status.Volumes != nil && !status.Volumes.Phase.Finished()) {
		return ctrl.Result{RequeueAfter: runRequeue}, nil
	}
	r.finish(restore)
	return ctrl.Result{}, nil
}

// source finds the Backup of a Restore and says whether it can be read:
// wait while it cannot yet, refuse when it never can. The Backup is
// returned only when it can.
func (r *RestoreReconciler) source(ctx context.Context, restore *kbov1.Restore) (backup *kbov1.Backup, wait, refuse string, err error) {
	var b kbov1.Backup
	name := restore.Spec.BackupRef.Name
	if err := r.Get(ctx, types.NamespacedName{Name: name}, &b); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, fmt.Sprintf("Backup %s does not exist", name), "", nil
		}
		return nil, "", "", err
	}
	switch {
	case !b.DeletionTimestamp.IsZero():
		return nil, "", fmt.Sprintf("Backup %s is being deleted", name), nil
	case b.Status.Phase == kbov1.BackupFailed:
		return nil, "", fmt.Sprintf("Backup %s failed: there is nothing to restore", name), nil
	case !b.Status.Phase.Restorable():
		return nil, fmt.Sprintf("Backup %s is not finished", name), "", nil
	}
	var storage kbov1.BackupStorage
	if err := r.Get(ctx, types.NamespacedName{Name: b.Spec.StorageRef.Name}, &storage); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, fmt.Sprintf("BackupStorage %s does not exist", b.Spec.StorageRef.Name), "", nil
		}
		return nil, "", "", err
	}
	if storage.Status.Phase != kbov1.BackupStorageReady {
		return nil, fmt.Sprintf("BackupStorage %s is not ready: %s", storage.Name, firstNonEmpty(storage.Status.Message, "its gateway is starting")), "", nil
	}
	return &b, "", "", nil
}

// start records the plan of the run in the status, or returns why the
// run cannot start.
func (r *RestoreReconciler) start(restore *kbov1.Restore, backup *kbov1.Backup) string {
	now := metav1.NewTime(r.Config.now())
	status := &restore.Status
	*status = kbov1.RestoreStatus{
		ObservedGeneration: restore.Generation,
		Phase:              kbov1.RestoreInProgress,
		StartTime:          &now,
		Conditions:         runConditions(restore.Generation, now, false, false, false, ""),
	}
	if restore.Spec.ManifestsEnabled() {
		status.Manifests = &kbov1.ManifestsRestoreStatus{Phase: kbov1.ComponentPending}
		if backup.Status.Manifests == nil || backup.Status.Manifests.Phase != kbov1.ComponentCompleted {
			status.Manifests.Phase, status.Manifests.Message = kbov1.ComponentSkipped, "the backup holds no manifests"
		}
	}
	if restore.Spec.VolumesEnabled() {
		items, refuse := r.planVolumes(restore, backup)
		if refuse != "" {
			return refuse
		}
		status.Volumes = &kbov1.VolumesRestoreStatus{Phase: kbov1.ComponentPending, Items: items}
		countRestoredVolumes(status.Volumes)
	}
	return ""
}

// selectsNamespace reports whether a Restore restores the volumes of a
// namespace of the backup: it passes the filter, and a system namespace or
// the operator's own is restored only when the Restore names it.
func (r *RestoreReconciler) selectsNamespace(restore *kbov1.Restore, namespace string) bool {
	if !filter.Namespaces(restore.Spec.NamespaceFilter)(namespace) {
		return false
	}
	if slices.Contains(systemNamespaces, namespace) || namespace == r.Config.Namespace {
		return restore.Spec.NamesVolumesOf(namespace)
	}
	return true
}

// targetNamespace returns the namespace of the cluster a namespace of the
// backup is restored into.
func targetNamespace(restore *kbov1.Restore, namespace string) string {
	return firstNonEmpty(restore.Spec.NamespaceMapping[namespace], namespace)
}

// planVolumes lists the volumes to restore, under their names in this
// cluster: the items of spec.volumes.items, each restored or explained;
// without items, the volumes the backup copied in the selected namespaces,
// only those of the claims includedObjects names when it names objects. A
// plan in which two items restore into one claim (two namespaces mapped
// onto one) is refused.
func (r *RestoreReconciler) planVolumes(restore *kbov1.Restore, backup *kbov1.Backup) ([]kbov1.VolumeRestoreStatus, string) {
	var copied []kbov1.VolumeBackupStatus
	if backup.Status.Volumes != nil {
		copied = backup.Status.Volumes.Items
	}
	completed := func(namespace, claim string) bool {
		return slices.ContainsFunc(copied, func(v kbov1.VolumeBackupStatus) bool {
			return v.Namespace == namespace && v.Name == claim && v.Phase == kbov1.ComponentCompleted
		})
	}
	newItem := func(namespace, claim, target string) kbov1.VolumeRestoreStatus {
		item := kbov1.VolumeRestoreStatus{Namespace: targetNamespace(restore, namespace), Name: target, Phase: kbov1.ComponentPending}
		if item.Namespace != namespace {
			item.SourceNamespace = namespace
		}
		if target != claim {
			item.SourceClaim = claim
		}
		return item
	}

	var items []kbov1.VolumeRestoreStatus
	seen := map[string]string{}
	if spec := restore.Spec.Volumes.Items; len(spec) > 0 {
		for _, it := range spec {
			item := newItem(it.Namespace, it.Claim, it.TargetClaimOrDefault())
			source := it.Namespace + "/" + it.Claim
			switch {
			case !r.selectsNamespace(restore, it.Namespace):
				item.Phase, item.Message = kbov1.ComponentSkipped, fmt.Sprintf("the namespace filter leaves out namespace %s", it.Namespace)
			case !completed(it.Namespace, it.Claim):
				item.Phase, item.Message = kbov1.ComponentFailed, fmt.Sprintf("the backup holds no completed copy of claim %s", source)
			}
			key := item.Namespace + "/" + item.Name
			if other, dup := seen[key]; dup {
				return nil, fmt.Sprintf("volumes.items restore %s and %s into the same claim %s", other, source, key)
			}
			seen[key] = source
			items = append(items, item)
		}
	} else {
		named := len(restore.Spec.Manifests.IncludedObjects) > 0
		for _, v := range copied {
			if v.Phase != kbov1.ComponentCompleted || !r.selectsNamespace(restore, v.Namespace) ||
				(named && !restore.Spec.Manifests.NamesClaim(v.Namespace, v.Name)) {
				continue
			}
			item := newItem(v.Namespace, v.Name, v.Name)
			key := item.Namespace + "/" + item.Name
			if _, dup := seen[key]; dup {
				continue // two namespaces mapped onto one: the first claim of a name wins
			}
			seen[key] = v.Namespace
			items = append(items, item)
		}
	}
	slices.SortFunc(items, func(a, b kbov1.VolumeRestoreStatus) int {
		if c := strings.Compare(a.Namespace, b.Namespace); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})
	return items, ""
}

// volumeItemOf returns the entry of spec.volumes.items a planned volume
// comes from; nil for a volume planned without items.
func volumeItemOf(restore *kbov1.Restore, item *kbov1.VolumeRestoreStatus) *kbov1.VolumeRestoreItem {
	namespace, claim := firstNonEmpty(item.SourceNamespace, item.Namespace), firstNonEmpty(item.SourceClaim, item.Name)
	for i := range restore.Spec.Volumes.Items {
		it := &restore.Spec.Volumes.Items[i]
		if it.Namespace == namespace && it.Claim == claim && it.TargetClaimOrDefault() == item.Name {
			return it
		}
	}
	return nil
}

func countRestoredVolumes(v *kbov1.VolumesRestoreStatus) {
	v.Total, v.Completed, v.Failed, v.Skipped = int32(len(v.Items)), 0, 0, 0
	active := 0
	for i := range v.Items {
		switch v.Items[i].Phase {
		case kbov1.ComponentCompleted:
			v.Completed++
		case kbov1.ComponentFailed, kbov1.ComponentPartiallyFailed:
			v.Failed++
		case kbov1.ComponentSkipped:
			v.Skipped++
		default:
			active++
		}
	}
	switch {
	case active > 0:
		v.Phase = kbov1.ComponentInProgress
	case v.Failed == 0:
		v.Phase = kbov1.ComponentCompleted
	case v.Completed > 0:
		v.Phase = kbov1.ComponentPartiallyFailed
	default:
		v.Phase = kbov1.ComponentFailed
	}
}

// stepManifests drives the object restore through its stages.
func (r *RestoreReconciler) stepManifests(ctx context.Context, restore *kbov1.Restore, backup *kbov1.Backup, access *storageAccess, expires time.Time, timedOut bool) error {
	part := restore.Status.Manifests
	if part == nil || part.Phase.Finished() {
		return nil
	}
	volumes := restore.Status.Volumes
	switch part.Stage {
	case "":
		stage := StageAll
		if volumes != nil && len(volumes.Items) > 0 {
			stage = StagePreVolumes
		}
		return r.startManifests(ctx, restore, backup, access, expires, timedOut, stage)
	case StageVolumes:
		if volumes != nil && !volumes.Phase.Finished() {
			return nil
		}
		return r.startManifests(ctx, restore, backup, access, expires, timedOut, StagePostVolumes)
	}

	key := types.NamespacedName{Namespace: r.Config.Namespace, Name: jobName(RoleManifestsRestore, string(restore.UID), part.Stage)}
	outcome, err := watchJob(ctx, r.Client, r.Reader, key, timedOut, r.Config.now())
	if err != nil {
		return err
	}
	switch {
	case !outcome.Done:
		// The objects an earlier stage failed stay what the message says.
		if part.Failed == 0 {
			part.Message = outcome.Waiting
		}
		return nil
	case outcome.Failure != "":
		part.Phase, part.Message = kbov1.ComponentFailed, clip(outcome.Failure)
		return nil
	}
	addStageResult(restore, outcome.Result)
	return nil
}

// addStageResult adds the result of a stage of the object restore that
// ran to its end. The part's message is that of the newest stage that has
// one: the objects that failed, and warnings such as a report that could
// not be written (on a read-only storage); a failure of an earlier stage
// is kept over warnings.
func addStageResult(restore *kbov1.Restore, res agent.Result) {
	part := restore.Status.Manifests
	part.Created += res.Created
	part.Updated += res.Updated
	part.Skipped += res.SkippedObjects
	part.Failed += res.Failed
	restore.Status.Warnings += res.Warnings
	if res.Failed > 0 || part.Failed == 0 {
		part.Message = clip(res.Message)
	}
	if part.Stage == StagePreVolumes {
		part.Stage = StageVolumes
		return
	}
	part.Phase = kbov1.ComponentCompleted
	if part.Failed > 0 {
		part.Phase = kbov1.ComponentPartiallyFailed
	}
}

// startManifests creates the Job of one stage of the object restore.
func (r *RestoreReconciler) startManifests(ctx context.Context, restore *kbov1.Restore, backup *kbov1.Backup, access *storageAccess, expires time.Time, timedOut bool, stage string) error {
	part := restore.Status.Manifests
	if timedOut {
		part.Phase, part.Message = kbov1.ComponentFailed, timedOutMessage
		return nil
	}
	cfg := r.Config
	prefix := layout.ManifestsPrefix(backup.Name)
	subject := "restore/" + restore.Name + "/manifests"
	token, err := access.token(gateway.AccessRead, prefix, subject, expires)
	if err != nil {
		return err
	}
	reportPrefix := layout.RestorePrefix(restore.Name)
	reportToken, err := access.token(gateway.AccessWrite, reportPrefix, subject, expires)
	if err != nil {
		return err
	}
	spec, err := json.Marshal(restore.Spec)
	if err != nil {
		return err
	}
	tmp, tmpMount := tmpVolume("tmp", "/tmp")
	job, err := cfg.buildJob(r.Scheme, agentJob{
		Name:      jobName(RoleManifestsRestore, string(restore.UID), stage),
		Namespace: cfg.Namespace, Role: RoleManifestsRestore, Owner: restore,
		Labels:  map[string]string{kbov1.LabelRestore: restore.Name, kbov1.LabelStorage: backup.Spec.StorageRef.Name},
		Command: RoleManifestsRestore,
		Env: append(gatewayEnv(access, token, prefix),
			corev1.EnvVar{Name: EnvReportToken, Value: reportToken},
			corev1.EnvVar{Name: EnvReportPrefix, Value: reportPrefix},
			corev1.EnvVar{Name: EnvSpec, Value: string(spec)},
			corev1.EnvVar{Name: EnvStage, Value: stage},
			corev1.EnvVar{Name: EnvName, Value: restore.Name},
			corev1.EnvVar{Name: EnvBackup, Value: backup.Name},
			corev1.EnvVar{Name: EnvNamespace, Value: cfg.Namespace},
		),
		Volumes:           []corev1.Volume{tmp},
		Mounts:            []corev1.VolumeMount{tmpMount},
		Pod:               restrictedPod(),
		Container:         restrictedContainer(),
		ServiceAccount:    cfg.RestoreServiceAccount,
		Resources:         restore.Spec.Manifests.Resources,
		PriorityClassName: restore.Spec.PriorityClassName,
		// The object restore runs on its own (docs/design.md §5.5).
		Bandwidth: bandwidthShare(restore.Spec.Bandwidth, 1),
		Deadline:  expires.Add(-tokenMargin).Sub(cfg.now()),
	})
	if err != nil {
		return err
	}
	if err := createJob(ctx, r.Client, job); err != nil {
		return err
	}
	part.Phase, part.Stage = kbov1.ComponentInProgress, stage
	if part.Failed == 0 {
		part.Message = "" // else it says what the pre-volumes stage failed
	}
	return nil
}

// stepVolumes reads the results of the volume Jobs that run and starts
// waiting ones, up to the run's parallelism.
func (r *RestoreReconciler) stepVolumes(ctx context.Context, restore *kbov1.Restore, backup *kbov1.Backup, access *storageAccess, expires time.Time, timedOut bool) error {
	volumes := restore.Status.Volumes
	if volumes == nil || volumes.Phase.Finished() {
		return nil
	}
	now := r.Config.now()
	running := 0
	for i := range volumes.Items {
		item := &volumes.Items[i]
		if item.Phase != kbov1.ComponentInProgress {
			continue
		}
		key := types.NamespacedName{Namespace: item.Namespace, Name: jobName(RoleVolumeRestore, string(restore.UID), item.Namespace, item.Name)}
		outcome, err := watchJob(ctx, r.Client, r.Reader, key, timedOut, now)
		if err != nil {
			return err
		}
		switch {
		case !outcome.Done:
			item.Message = outcome.Waiting
			running++
		case outcome.Failure != "":
			item.Phase, item.Message = kbov1.ComponentFailed, clip(outcome.Failure)
		case outcome.Result.Skipped && outcome.EarlierFailure != "":
			// The retry found the claim filled by the attempt that failed
			// (a damaged chunk, a lost connection): the claim holds part
			// of the backup, which is a failure, not a claim left alone.
			item.Phase = kbov1.ComponentFailed
			item.Message = clip("the restore failed and the claim holds part of the backup: " + outcome.EarlierFailure)
		case outcome.Result.Skipped:
			item.Phase, item.Message = kbov1.ComponentSkipped, clip(outcome.Result.Message)
		default:
			res := outcome.Result
			item.Phase, item.Message = kbov1.ComponentCompleted, ""
			item.Node = firstNonEmpty(res.Node, outcome.Node, item.Node)
			item.Files, item.Bytes, item.SkippedFiles, item.Warnings = res.Files, res.Bytes, res.SkippedFiles, res.Warnings
		}
	}
	for i := range volumes.Items {
		item := &volumes.Items[i]
		if item.Phase != kbov1.ComponentPending {
			continue
		}
		if timedOut {
			item.Phase, item.Message = kbov1.ComponentFailed, timedOutMessage
			continue
		}
		if running >= restore.Spec.Volumes.ParallelismOrDefault() {
			break
		}
		if err := r.startVolume(ctx, restore, backup, access, expires, item); err != nil {
			return err
		}
		if item.Phase == kbov1.ComponentInProgress {
			running++
		}
	}
	countRestoredVolumes(volumes)
	return nil
}

// startVolume creates the Job that fills one claim, or records why the
// claim cannot be filled.
func (r *RestoreReconciler) startVolume(ctx context.Context, restore *kbov1.Restore, backup *kbov1.Backup, access *storageAccess, expires time.Time, item *kbov1.VolumeRestoreStatus) error {
	cfg := r.Config
	var claim corev1.PersistentVolumeClaim
	if err := r.Reader.Get(ctx, types.NamespacedName{Namespace: item.Namespace, Name: item.Name}, &claim); err != nil {
		if apierrors.IsNotFound(err) {
			item.Phase = kbov1.ComponentFailed
			item.Message = "the claim does not exist: restore it with the manifests or create it first"
			return nil
		}
		return err
	}
	switch {
	case !claim.DeletionTimestamp.IsZero():
		item.Phase, item.Message = kbov1.ComponentFailed, "the claim is being deleted"
		return nil
	case claim.Spec.VolumeMode != nil && *claim.Spec.VolumeMode == corev1.PersistentVolumeBlock:
		item.Phase, item.Message = kbov1.ComponentFailed, "block volumes are not supported"
		return nil
	}
	consumers, err := claimConsumers(ctx, r.Reader, item.Namespace, item.Name)
	if err != nil {
		return err
	}
	if len(consumers) > 0 {
		item.Phase = kbov1.ComponentFailed
		item.Message = fmt.Sprintf("the claim is in use by pod %s: stop the workload before restoring into its volume", consumers[0].Name)
		return nil
	}
	enforce, err := enforcedLevel(ctx, r.Reader, item.Namespace)
	if err != nil {
		return err
	}
	sourceNamespace, sourceClaim := firstNonEmpty(item.SourceNamespace, item.Namespace), firstNonEmpty(item.SourceClaim, item.Name)
	prefix := layout.VolumePrefix(backup.Name, sourceNamespace, sourceClaim)
	source, err := r.volumeSource(ctx, backup, prefix, sourceNamespace, sourceClaim)
	if err != nil {
		return err
	}
	if source.broken != "" {
		item.Phase, item.Message = kbov1.ComponentFailed, clip(source.broken)
		return nil
	}
	var stored *workloadIDs
	if runsAsWorkload(restore.Spec.Volumes.RunAsOrDefault(), enforce) {
		stored = source.ids
	}
	identity := volumeIdentity(restore.Spec.Volumes.RunAsOrDefault(), enforce, nil, item.Name, stored, true)

	subject := "restore/" + restore.Name + "/volume/" + item.Namespace + "/" + item.Name
	token, err := access.token(gateway.AccessRead, prefix, subject, expires)
	if err != nil {
		return err
	}
	env := append(gatewayEnv(access, token, prefix),
		corev1.EnvVar{Name: EnvNamespace, Value: item.Namespace},
		corev1.EnvVar{Name: EnvClaim, Value: item.Name},
		corev1.EnvVar{Name: EnvOverwrite, Value: fmt.Sprint(restore.Spec.Volumes.Overwrite)},
		corev1.EnvVar{Name: EnvBackup, Value: backup.Name},
	)
	if spec := volumeItemOf(restore, item); spec != nil {
		if len(spec.Paths) > 0 {
			paths, err := json.Marshal(spec.Paths)
			if err != nil {
				return err
			}
			env = append(env, corev1.EnvVar{Name: EnvPaths, Value: string(paths)})
		}
		if spec.TargetPath != "" {
			env = append(env, corev1.EnvVar{Name: EnvTargetPath, Value: string(spec.TargetPath)})
		}
	}
	if len(source.parents) > 0 {
		chain, err := chainEnv(access, expires, subject, source.parents, sourceNamespace, sourceClaim)
		if err != nil {
			return err
		}
		env = append(env, chain)
	}
	tmp, tmpMount := tmpVolume("tmp", "/tmp")
	job, err := cfg.buildJob(r.Scheme, agentJob{
		Name:      jobName(RoleVolumeRestore, string(restore.UID), item.Namespace, item.Name),
		Namespace: item.Namespace, Role: RoleVolumeRestore, Owner: restore,
		Labels:      map[string]string{kbov1.LabelRestore: restore.Name, kbov1.LabelStorage: backup.Spec.StorageRef.Name},
		Annotations: map[string]string{kbov1.AnnotationVolume: item.Namespace + "/" + item.Name},
		Command:     RoleVolumeRestore,
		Env:         env,
		Volumes: []corev1.Volume{tmp, {Name: "data", VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: item.Name},
		}}},
		Mounts:            []corev1.VolumeMount{tmpMount, {Name: "data", MountPath: VolumeMountPath}},
		Pod:               identity.Pod,
		Container:         identity.Container,
		Resources:         restore.Spec.Volumes.Resources,
		PriorityClassName: restore.Spec.PriorityClassName,
		Bandwidth:         bandwidthShare(restore.Spec.Bandwidth, restoreVolumeAgents(restore)),
		Deadline:          expires.Add(-tokenMargin).Sub(cfg.now()),
	})
	if err != nil {
		return err
	}
	if err := createJob(ctx, r.Client, job); err != nil {
		return err
	}
	item.Phase, item.Message = kbov1.ComponentInProgress, ""
	return nil
}

// volumeCopy is what the descriptors in the storage say about the copy of
// a volume a restore reads.
type volumeCopy struct {
	// ids are the user and groups the volume was read with at backup
	// time; nil when the descriptor does not record them.
	ids *workloadIDs
	// parents of an incremental copy, the full copy first.
	parents []string
	// broken says why the copy cannot be restored.
	broken string
}

// volumeSource reads the descriptor of the copy of a volume, and for an
// incremental copy those of its chain.
func (r *RestoreReconciler) volumeSource(ctx context.Context, backup *kbov1.Backup, prefix, namespace, claim string) (volumeCopy, error) {
	var out volumeCopy
	gw, err := r.open(ctx, backup.Spec.StorageRef.Name)
	if err != nil {
		return out, err
	}
	defer gw.Close()
	descriptor, err := artifact.ReadDescriptor(ctx, gw, prefix)
	switch {
	case errors.Is(err, store.ErrNotFound), errors.Is(err, artifact.ErrCorrupt):
		out.broken = "the copy cannot be read from the storage: " + err.Error()
		return out, nil
	case err != nil:
		return out, fmt.Errorf("read volume descriptor: %w", err)
	}
	details := descriptor.Volume
	if details == nil {
		out.broken = prefix + " does not hold the copy of a volume"
		return out, nil
	}
	if details.User != nil && details.Group != nil && *details.User != 0 {
		out.ids = &workloadIDs{User: *details.User, Group: *details.Group, Groups: details.Groups}
	}
	out.parents, err = resolveChain(ctx, gw, descriptor, namespace, claim)
	if errors.Is(err, errBrokenChain) {
		out.broken = err.Error()
		return out, nil
	}
	return out, err
}

// finish sets the final status.
func (r *RestoreReconciler) finish(restore *kbov1.Restore) {
	status := &restore.Status
	now := metav1.NewTime(r.Config.now())
	var parts []kbov1.ComponentPhase
	var messages, warnings []string
	if m := status.Manifests; m != nil {
		parts = append(parts, m.Phase)
		switch {
		case m.Failed > 0 || m.Phase == kbov1.ComponentFailed:
			messages = append(messages, "manifests: "+firstNonEmpty(m.Message, fmt.Sprintf("%d objects failed", m.Failed)))
		case m.Message != "":
			warnings = append(warnings, "manifests: "+m.Message)
		}
	}
	if v := status.Volumes; v != nil {
		parts = append(parts, v.Phase)
		for i := range v.Items {
			status.Warnings += v.Items[i].Warnings
		}
		if v.Failed > 0 {
			messages = append(messages, fmt.Sprintf("volumes: %d of %d failed", v.Failed, v.Total))
		}
	}
	completed, partiallyFailed, failed := summarize(parts...)
	status.Message = ""
	switch {
	case len(messages) > 0:
		status.Message = clip(joinMessages(messages))
	case len(warnings) > 0:
		// Nothing failed: the message says what the warnings were.
		status.Message = clip(joinMessages(warnings))
	}
	switch {
	case completed:
		status.Phase = kbov1.RestoreCompleted
	case partiallyFailed:
		status.Phase = kbov1.RestorePartiallyFailed
	case failed:
		status.Phase = kbov1.RestoreFailed
	}
	status.CompletionTime = &now
	status.Conditions = runConditions(restore.Generation, now, completed, partiallyFailed, failed, status.Message)
}

// fail ends a run that could not start.
func (r *RestoreReconciler) fail(restore *kbov1.Restore, message string) {
	now := metav1.NewTime(r.Config.now())
	status := &restore.Status
	status.Phase, status.Message = kbov1.RestoreFailed, clip(message)
	status.CompletionTime = &now
	status.Conditions = runConditions(restore.Generation, now, false, false, true, status.Message)
}

func (r *RestoreReconciler) open(ctx context.Context, storage string) (gatewayClient, error) {
	return openGateway(ctx, r.Open, r.Config, r.Client, storage)
}

// SetupWithManager registers the reconciler.
func (r *RestoreReconciler) SetupWithManager(mgr ctrl.Manager) error {
	wake := func(match func(*kbov1.Restore, client.Object) bool) handler.EventHandler {
		return handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
			var restores kbov1.RestoreList
			if err := r.List(ctx, &restores); err != nil {
				return nil
			}
			var requests []reconcile.Request
			for i := range restores.Items {
				rs := &restores.Items[i]
				if !rs.Status.Phase.Finished() && match(rs, obj) {
					requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{Name: rs.Name}})
				}
			}
			return requests
		})
	}
	return ctrl.NewControllerManagedBy(mgr).
		Named("restore").
		For(&kbov1.Restore{}).
		Owns(&batchv1.Job{}).
		// A Backup that finishes, or is imported, wakes the Restores that wait for it.
		Watches(&kbov1.Backup{}, wake(func(rs *kbov1.Restore, obj client.Object) bool {
			return rs.Spec.BackupRef.Name == obj.GetName()
		})).
		Watches(&kbov1.BackupStorage{}, wake(func(*kbov1.Restore, client.Object) bool { return true })).
		WithOptions(controller.Options{MaxConcurrentReconciles: 2}).
		Complete(r)
}
