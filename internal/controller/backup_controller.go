package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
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
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
	"github.com/Shavell/kbo/internal/layout"
	"github.com/Shavell/kbo/internal/store"
)

const (
	// runRequeue is how often a run in progress is looked at when no Job
	// event arrives: it picks up timeouts and reasons pods wait for.
	runRequeue = 10 * time.Second
	// tokenMargin is how much longer than the run an agent's token is valid.
	tokenMargin = time.Hour
	// agentStopGrace bounds how long the deletion of a Backup waits for the
	// pods of its run to end before it deletes the stored data.
	agentStopGrace = 2 * time.Minute
)

// BackupReconciler reconciles Backup objects: it plans a run, drives its
// Jobs, writes the index and deletes the data with the object
// (docs/design.md §6.2).
type BackupReconciler struct {
	client.Client
	// Reader reads from the API server what the operator does not cache.
	Reader   client.Reader
	Scheme   *runtime.Scheme
	Recorder events.EventRecorder
	Config   *Config
	// KubernetesVersion of the cluster, recorded in every backup.
	KubernetesVersion string
	// Open opens a storage's gateway; nil uses the real one.
	Open gatewayOpener
	// Exec runs hook commands in workload pods; nil makes every hook fail.
	Exec PodExecutor

	hooks      *hookRunner
	hooksOnce  sync.Once
	hookEvents chan event.GenericEvent
}

// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups=apps,resources=deployments;statefulsets;daemonsets,verbs=get;list
// +kubebuilder:rbac:groups=batch,resources=cronjobs,verbs=get;list
// +kubebuilder:rbac:groups="",resources=pods;persistentvolumeclaims;persistentvolumes;namespaces;nodes;events,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=pods/exec,verbs=get;create
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=create;delete
// +kubebuilder:rbac:groups=snapshot.storage.k8s.io,resources=volumesnapshots,verbs=get;list;create;delete
// +kubebuilder:rbac:groups=snapshot.storage.k8s.io,resources=volumesnapshotclasses,verbs=get;list

// Reconcile moves one Backup forward.
func (r *BackupReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var backup kbov1.Backup
	if err := r.Get(ctx, req.NamespacedName, &backup); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !backup.DeletionTimestamp.IsZero() {
		return r.finalize(ctx, &backup)
	}
	if backup.Labels[kbov1.LabelImported] == "true" && backup.Status.Phase == "" {
		// Created from an index a moment ago; its status follows. It must
		// never be mistaken for a new run.
		return ctrl.Result{}, nil
	}
	if err := patchFinalizer(ctx, r.Client, &backup, true); err != nil {
		return ctrl.Result{}, fmt.Errorf("add finalizer: %w", err)
	}
	if backup.Status.Phase.Finished() {
		return r.afterFinish(ctx, &backup)
	}

	before := backup.Status.DeepCopy()
	result, runErr := r.run(ctx, &backup)
	if !equality.Semantic.DeepEqual(before, &backup.Status) {
		fitStatus(&backup.Status)
		if err := r.Status().Update(ctx, &backup); err != nil {
			if apierrors.IsConflict(err) {
				return ctrl.Result{RequeueAfter: time.Second}, nil
			}
			return ctrl.Result{}, errors.Join(runErr, fmt.Errorf("update status: %w", err))
		}
		r.announce(&backup, before.Phase)
	}
	return result, runErr
}

// announce emits an Event when the phase changed.
func (r *BackupReconciler) announce(backup *kbov1.Backup, previous kbov1.BackupPhase) {
	phase := backup.Status.Phase
	if phase == previous {
		return
	}
	switch phase {
	case kbov1.BackupInProgress:
		r.Recorder.Eventf(backup, nil, corev1.EventTypeNormal, "Started", "Backup", "Backup to storage %s started", backup.Spec.StorageRef.Name)
		r.plannedHookEvents(backup)
	case kbov1.BackupCompleted:
		r.Recorder.Eventf(backup, nil, corev1.EventTypeNormal, ReasonCompleted, "Backup", "Backup completed, %s stored", backup.Status.Size)
	case kbov1.BackupPartiallyFailed, kbov1.BackupFailed:
		r.Recorder.Eventf(backup, nil, corev1.EventTypeWarning, string(phase), "Backup", "%s", firstNonEmpty(backup.Status.Message, "The backup failed"))
	}
}

// run advances a Backup that is not finished. It changes backup.Status in
// memory; the caller stores it.
func (r *BackupReconciler) run(ctx context.Context, backup *kbov1.Backup) (ctrl.Result, error) {
	status := &backup.Status
	now := r.Config.now()
	status.ObservedGeneration = backup.Generation
	timeout := backup.Spec.TimeoutOrDefault()

	if status.Phase == "" || status.Phase == kbov1.BackupPending {
		wait, refuse, err := r.storageState(ctx, backup.Spec.StorageRef.Name)
		if err != nil {
			return ctrl.Result{}, err
		}
		if refuse == "" && wait != "" && now.Sub(backup.CreationTimestamp.Time) > timeout {
			refuse = "gave up after " + timeout.String() + ": " + wait
		}
		if refuse != "" {
			r.fail(backup, refuse)
			return ctrl.Result{}, nil
		}
		if wait != "" {
			status.Phase, status.Message = kbov1.BackupPending, wait
			status.Conditions = runConditions(backup.Generation, metav1.NewTime(now), false, false, false, "")
			return ctrl.Result{RequeueAfter: notReadyRequeue}, nil
		}
		if err := r.start(ctx, backup); err != nil {
			return ctrl.Result{}, err
		}
		if status.Phase.Finished() {
			return ctrl.Result{}, nil
		}
		// The parents of incremental copies are in the stored status
		// before a Job reads one: the deletion of a parent looks there for
		// the Backups that depend on it (docs/design.md §6.2).
		if plansIncremental(status) {
			return ctrl.Result{RequeueAfter: time.Millisecond}, nil
		}
	}

	timedOut := now.After(status.StartTime.Add(timeout))
	// While the storage cannot be asked whether the run finished long ago
	// (see adoptIndex), nothing new starts; the Jobs that run are still
	// read and the post-backup hooks they owe still run, so that no
	// workload stays quiesced while the storage is down. The run is looked
	// at again soon, not after an ever longer backoff, so that it ends at
	// its timeout.
	adopted, unreachable := r.adoptIndex(ctx, backup)
	if adopted {
		return ctrl.Result{}, nil
	}
	access, err := r.Config.loadAccess(ctx, r.Client, backup.Spec.StorageRef.Name)
	if err != nil {
		if timedOut {
			r.fail(backup, "the storage went away during the run: "+err.Error())
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}
	expires := status.StartTime.Add(timeout + tokenMargin)
	hold := unreachable != nil
	if err := r.stepEtcd(ctx, backup, access, expires, timedOut, hold); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.stepManifests(ctx, backup, access, expires, timedOut, hold); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.stepVolumes(ctx, backup, access, expires, timedOut, hold); err != nil {
		return ctrl.Result{}, err
	}
	switch {
	case hold && timedOut:
		r.fail(backup, "the storage could not be reached before the run's timeout: "+unreachable.Error())
		return ctrl.Result{}, nil
	case hold:
		logf.FromContext(ctx).Info("the storage cannot be reached; the run waits", "error", unreachable.Error())
		return ctrl.Result{RequeueAfter: runRequeue}, nil
	case !partsFinished(status):
		return ctrl.Result{RequeueAfter: runRequeue}, nil
	}
	if err := r.finish(ctx, backup); err != nil {
		// The index cannot be written (the storage went away or is full):
		// try again until the run's timeout, then give up.
		if timedOut {
			r.fail(backup, "the index could not be written before the run's timeout: "+err.Error())
			return ctrl.Result{}, nil
		}
		logf.FromContext(ctx).Info("finishing the run failed; it is tried again", "error", err.Error())
		return ctrl.Result{RequeueAfter: runRequeue}, nil
	}
	return ctrl.Result{}, nil
}

// storageState says whether the storage of a new run can be used: wait is
// set while it cannot yet, refuse when it never can.
func (r *BackupReconciler) storageState(ctx context.Context, name string) (wait, refuse string, err error) {
	var storage kbov1.BackupStorage
	if err := r.Get(ctx, types.NamespacedName{Name: name}, &storage); err != nil {
		if apierrors.IsNotFound(err) {
			return fmt.Sprintf("BackupStorage %s does not exist", name), "", nil
		}
		return "", "", err
	}
	switch {
	case !storage.DeletionTimestamp.IsZero():
		return "", fmt.Sprintf("BackupStorage %s is being deleted", name), nil
	case storage.Spec.ReadOnly:
		return "", fmt.Sprintf("BackupStorage %s is read-only", name), nil
	case storage.Status.Phase != kbov1.BackupStorageReady:
		return fmt.Sprintf("BackupStorage %s is not ready: %s", name, firstNonEmpty(storage.Status.Message, "its gateway is starting")), "", nil
	}
	return "", "", nil
}

// start plans the run and records the plan in the status.
func (r *BackupReconciler) start(ctx context.Context, backup *kbov1.Backup) error {
	status := &backup.Status
	gw, err := r.open(ctx, backup.Spec.StorageRef.Name)
	if err != nil {
		return err
	}
	defer gw.Close()
	// Never write over a backup that is already there under this name:
	// another cluster's, or one whose object was deleted with its data kept.
	if _, err := gw.Stat(ctx, layout.IndexKey(backup.Name)); err == nil {
		r.fail(backup, fmt.Sprintf("a backup named %s already exists in the storage; nothing was written", backup.Name))
		return nil
	} else if !errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("look for an existing backup: %w", err)
	}

	var system corev1.Namespace
	if err := r.Reader.Get(ctx, types.NamespacedName{Name: metav1.NamespaceSystem}, &system); err != nil {
		return err
	}
	var nodes corev1.NodeList
	if err := r.Reader.List(ctx, &nodes); err != nil {
		return err
	}
	var controlPlane corev1.PodList
	if err := r.Reader.List(ctx, &controlPlane, client.InNamespace(metav1.NamespaceSystem),
		client.MatchingLabels{labelTier: tierControlPlane}); err != nil {
		return err
	}
	var volumes *kbov1.VolumesBackupStatus
	applications := applicationStatus(&backup.Spec)
	if backup.Spec.VolumesEnabled() {
		items, apps, err := r.planVolumes(ctx, backup)
		if err != nil {
			return err
		}
		switch {
		case apps != nil && apps.Failure != "":
			volumes = &kbov1.VolumesBackupStatus{Phase: kbov1.ComponentFailed, Message: apps.Failure}
		default:
			if err := r.planIncremental(ctx, backup, items); err != nil {
				return err
			}
			volumes = &kbov1.VolumesBackupStatus{Phase: kbov1.ComponentPending, Items: items}
			if backup.Spec.Volumes.HooksEnabled() {
				if volumes.Hooks, err = r.planHooks(ctx, items); err != nil {
					return err
				}
			}
			countVolumes(volumes)
			if apps != nil {
				for i := range applications {
					applications[i].Claims = &apps.Claims[i]
				}
				if len(items) == 0 {
					volumes.Message = "the closures of the applications hold no PersistentVolumeClaim the filters select"
				}
			}
		}
	}

	now := metav1.NewTime(r.Config.now())
	*status = kbov1.BackupStatus{
		ObservedGeneration: backup.Generation,
		Phase:              kbov1.BackupInProgress,
		StartTime:          &now,
		Path:               layout.BackupPrefix(backup.Name),
		FormatVersion:      layout.BaseFormatVersion,
		Version:            r.Config.Version,
		Cluster: &kbov1.ClusterInfo{
			UID:               string(system.UID),
			KubernetesVersion: r.KubernetesVersion,
			Distribution:      clusterDistribution(nodes.Items, controlPlane.Items),
		},
		Volumes:      volumes,
		Applications: applications,
		Conditions:   runConditions(backup.Generation, now, false, false, false, ""),
	}
	if backup.Spec.EtcdEnabled() {
		status.Etcd = &kbov1.EtcdBackupStatus{Phase: kbov1.ComponentPending}
	}
	if backup.Spec.ManifestsEnabled() {
		status.Manifests = &kbov1.ManifestsBackupStatus{Phase: kbov1.ComponentPending}
	}
	if backup.Spec.TTL != nil && backup.Spec.TTL.Duration > 0 {
		expires := metav1.NewTime(now.Add(backup.Spec.TTL.Duration))
		status.ExpiresAt = &expires
	}
	if !planFits(status) {
		// The API server would refuse every update of this status: fail
		// now, with the counts only, instead of retrying for ever.
		status.Volumes.Items, status.Volumes.Hooks = nil, nil
		status.Volumes.Phase = kbov1.ComponentFailed
		r.fail(backup, fmt.Sprintf("the run selects %d volumes: their status would exceed the size of an object the API server stores; "+
			"select fewer volumes per Backup (spec.volumes namespaces or labelSelector)", status.Volumes.Total))
	}
	return nil
}

// partsFinished reports whether every part of the run reached its end.
func partsFinished(status *kbov1.BackupStatus) bool {
	return (status.Etcd == nil || status.Etcd.Phase.Finished()) &&
		(status.Manifests == nil || status.Manifests.Phase.Finished()) &&
		(status.Volumes == nil || status.Volumes.Phase.Finished())
}

// finish computes the outcome, writes the index and sets the final status.
// The index is written before the status says the run is over: when the
// write fails the run stays in progress and finish is tried again.
func (r *BackupReconciler) finish(ctx context.Context, backup *kbov1.Backup) error {
	if mayHaveSnapshots(backup) {
		if err := r.removeSnapshots(ctx, backup); err != nil {
			return err
		}
	}
	final := backup.Status.DeepCopy()
	now := metav1.NewTime(r.Config.now())
	var parts []kbov1.ComponentPhase
	var messages []string
	final.StoredBytes, final.Warnings = 0, 0
	if e := final.Etcd; e != nil {
		parts = append(parts, e.Phase)
		final.StoredBytes += e.StoredBytes
		if e.Phase == kbov1.ComponentSkipped {
			final.Warnings++
		}
		if e.Phase == kbov1.ComponentFailed {
			messages = append(messages, "datastore: "+e.Message)
		}
	}
	if m := final.Manifests; m != nil {
		parts = append(parts, m.Phase)
		final.StoredBytes += m.StoredBytes
		final.Warnings += m.Warnings
		if m.Phase == kbov1.ComponentFailed {
			messages = append(messages, "manifests: "+m.Message)
		}
	}
	if v := final.Volumes; v != nil {
		parts = append(parts, v.Phase)
		final.StoredBytes += v.StoredBytes
		for i := range v.Items {
			final.Warnings += v.Items[i].Warnings
		}
		final.Warnings += hookWarnings(v)
		switch {
		case v.Failed > 0:
			messages = append(messages, fmt.Sprintf("volumes: %d of %d failed", v.Failed, v.Total))
		case v.Phase == kbov1.ComponentFailed && v.Message != "":
			messages = append(messages, "volumes: "+v.Message)
		}
	}
	completed, partiallyFailed, failed := summarize(parts...)
	final.Message = ""
	if len(messages) > 0 {
		final.Message = clip(joinMessages(messages))
	}
	switch {
	case completed:
		final.Phase = kbov1.BackupCompleted
	case partiallyFailed:
		final.Phase = kbov1.BackupPartiallyFailed
	case failed:
		final.Phase = kbov1.BackupFailed
	}
	final.CompletionTime = &now
	final.Size = layout.HumanSize(final.StoredBytes)
	final.FormatVersion = int32(indexFormat(final))
	final.Conditions = runConditions(backup.Generation, now, completed, partiallyFailed, failed, final.Message)

	gw, err := r.open(ctx, backup.Spec.StorageRef.Name)
	if err != nil {
		return err
	}
	defer gw.Close()
	if failed {
		// Nothing usable: leave no half of a backup behind, unless the
		// directory holds a finished index of this run (see adoptIndex).
		index, err := layout.ReadIndex(ctx, gw, backup.Name)
		switch {
		case err == nil && index.Backup.UID == backup.UID && index.Backup.Status.Phase.Finished():
			backup.Status = index.Backup.Status
			backup.Status.ObservedGeneration = backup.Generation
			return nil
		case err != nil && !errors.Is(err, store.ErrNotFound) && !errors.Is(err, layout.ErrInvalidIndex):
			return fmt.Errorf("look for a finished index: %w", err)
		}
		// Best effort: when it fails, the finished run tries again
		// (removeFailedRun).
		if _, err := gw.DeletePrefix(ctx, layout.BackupPrefix(backup.Name)); err == nil {
			final.Path = ""
		}
	} else {
		// What a failed part stored before it failed is no part of the
		// backup: its chunks, and uploads it left pending, go (best effort).
		for _, prefix := range failedParts(backup.Name, final) {
			_, _ = gw.DeletePrefix(ctx, prefix)
		}
		index := layout.Index{FormatVersion: int(final.FormatVersion), Backup: kbov1.Backup{
			TypeMeta: metav1.TypeMeta{APIVersion: kbov1.GroupVersion.String(), Kind: "Backup"},
			ObjectMeta: metav1.ObjectMeta{
				Name: backup.Name, UID: backup.UID, Labels: backup.Labels, Annotations: backup.Annotations,
				CreationTimestamp: backup.CreationTimestamp,
			},
			Spec:   backup.Spec,
			Status: *final,
		}}
		data, err := json.MarshalIndent(index, "", "  ")
		if err != nil {
			return err
		}
		if _, err := gw.Put(ctx, layout.IndexKey(backup.Name), bytes.NewReader(append(data, '\n'))); err != nil {
			return fmt.Errorf("write index: %w", err)
		}
	}
	backup.Status = *final
	return nil
}

// failedParts returns the artifact directories of the parts of a run that
// failed and so may hold some of their data.
func failedParts(backup string, status *kbov1.BackupStatus) []string {
	var prefixes []string
	if e := status.Etcd; e != nil && e.Phase == kbov1.ComponentFailed {
		prefixes = append(prefixes, layout.EtcdPrefix(backup))
	}
	if m := status.Manifests; m != nil && m.Phase == kbov1.ComponentFailed {
		prefixes = append(prefixes, layout.ManifestsPrefix(backup))
	}
	if v := status.Volumes; v != nil {
		for i := range v.Items {
			if item := &v.Items[i]; item.Phase == kbov1.ComponentFailed {
				prefixes = append(prefixes, layout.VolumePrefix(backup, item.Namespace, item.Name))
			}
		}
	}
	return prefixes
}

// indexFormat returns the storage format of a backup's index: the format
// of incremental copies when it holds one, which older readers must not
// take for a full copy.
func indexFormat(status *kbov1.BackupStatus) int {
	if v := status.Volumes; v != nil {
		for i := range v.Items {
			if v.Items[i].Phase == kbov1.ComponentCompleted && v.Items[i].Type == kbov1.VolumeCopyIncremental {
				return layout.IncrementalFormatVersion
			}
		}
	}
	return layout.BaseFormatVersion
}

// fail ends a run that never stored anything.
func (r *BackupReconciler) fail(backup *kbov1.Backup, message string) {
	now := metav1.NewTime(r.Config.now())
	status := &backup.Status
	status.Phase, status.Message = kbov1.BackupFailed, clip(message)
	status.CompletionTime = &now
	status.Conditions = runConditions(backup.Generation, now, false, false, true, status.Message)
}

// afterFinish cleans up after a finished run and deletes the Backup when
// its TTL has passed.
func (r *BackupReconciler) afterFinish(ctx context.Context, backup *kbov1.Backup) (ctrl.Result, error) {
	// A run that ended early (the storage went away) may still owe a
	// post-backup hook.
	if result, waits, err := r.settleHooksAndSave(ctx, backup); waits || err != nil {
		return result, err
	}
	if err := r.removeRunJobs(ctx, kbov1.LabelBackup, backup.Name); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.removeFailedRun(ctx, backup); err != nil {
		return ctrl.Result{}, err
	}
	expires := backup.Status.ExpiresAt
	if expires == nil {
		return ctrl.Result{}, nil
	}
	if left := expires.Sub(r.Config.now()); left > 0 {
		return ctrl.Result{RequeueAfter: left}, nil
	}
	r.Recorder.Eventf(backup, nil, corev1.EventTypeNormal, "Expired", "Delete", "The backup's TTL of %s has passed", backup.Spec.TTL.Duration)
	return ctrl.Result{}, client.IgnoreNotFound(r.Delete(ctx, backup))
}

// removeFailedRun removes what a Failed run stored before it failed, when
// that could not be done as it ended (the storage could not be reached),
// and then clears status.path: the run owns no directory any more. A
// directory that holds a finished index of this very run is not removed:
// the run took the status of that index instead (see adoptIndex). While the
// storage is not ready nothing happens; it wakes the Backup when it is.
func (r *BackupReconciler) removeFailedRun(ctx context.Context, backup *kbov1.Backup) error {
	if backup.Status.Phase != kbov1.BackupFailed || backup.Status.Path == "" {
		return nil
	}
	var storage kbov1.BackupStorage
	if err := r.Get(ctx, types.NamespacedName{Name: backup.Spec.StorageRef.Name}, &storage); err != nil {
		return client.IgnoreNotFound(err)
	}
	if !storage.DeletionTimestamp.IsZero() || storage.Spec.ReadOnly || storage.Status.Phase != kbov1.BackupStorageReady {
		return nil
	}
	gw, err := r.open(ctx, storage.Name)
	if err != nil {
		return err
	}
	defer gw.Close()
	index, err := layout.ReadIndex(ctx, gw, backup.Name)
	switch {
	case err == nil && index.Backup.UID == backup.UID && index.Backup.Status.Phase.Finished():
		backup.Status = index.Backup.Status
		backup.Status.ObservedGeneration = backup.Generation
		fitStatus(&backup.Status)
		return r.Status().Update(ctx, backup)
	case err != nil && !errors.Is(err, store.ErrNotFound) && !errors.Is(err, layout.ErrInvalidIndex):
		return fmt.Errorf("look for a finished index: %w", err)
	}
	if _, err := gw.DeletePrefix(ctx, layout.BackupPrefix(backup.Name)); err != nil {
		return fmt.Errorf("remove what the failed run stored: %w", err)
	}
	backup.Status.Path = ""
	fitStatus(&backup.Status)
	return r.Status().Update(ctx, backup)
}

// removeRunJobs deletes the Jobs of a finished run, except the failed
// ones, which stay for inspection until their TTL or their owner goes. A
// finished run reads no Job any more, so one that still runs is left
// over: typically from a run that took its status from its index after
// the cluster's datastore was restored from a snapshot taken during the
// run (see adoptIndex). Its pod, which the kubelet finds again, would run
// the agent once more.
func (r *BackupReconciler) removeRunJobs(ctx context.Context, label, owner string) error {
	return removeRunJobs(ctx, r.Client, label, owner)
}

func removeRunJobs(ctx context.Context, c client.Client, label, owner string) error {
	var jobs batchv1.JobList
	if err := c.List(ctx, &jobs, client.MatchingLabels{kbov1.LabelManagedBy: kbov1.ManagedByValue, label: owner}); err != nil {
		return err
	}
	for i := range jobs.Items {
		if finished, succeeded := jobFinished(&jobs.Items[i]); !finished || succeeded {
			err := c.Delete(ctx, &jobs.Items[i], client.PropagationPolicy(metav1.DeletePropagationBackground))
			if client.IgnoreNotFound(err) != nil {
				return err
			}
		}
	}
	return nil
}

// finalize deletes the stored data of a Backup that is being deleted,
// unless something says to keep it, and then lets the object go.
func (r *BackupReconciler) finalize(ctx context.Context, backup *kbov1.Backup) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(backup, kbov1.Finalizer) {
		return ctrl.Result{}, nil
	}
	// A run deleted while it reads snapshots leaves none behind.
	if err := r.removeSnapshots(ctx, backup); err != nil {
		return ctrl.Result{}, err
	}
	// A run deleted while it is in progress still runs the post-backup
	// hooks of the pods whose pre-backup hooks ran.
	if result, waits, err := r.settleHooksAndSave(ctx, backup); waits || err != nil {
		return result, err
	}
	// An agent still running would go on writing into the directory
	// deleted below, and leave what it writes behind: its Job goes first,
	// and the data waits for its pod to end (for a while: a pod on a node
	// that is down never reports its end).
	if !backup.Status.Phase.Finished() {
		running, err := stopAgents(ctx, r.Client, r.Reader, kbov1.LabelBackup, backup.Name)
		if err != nil {
			return ctrl.Result{}, err
		}
		if running && r.Config.now().Sub(backup.DeletionTimestamp.Time) < agentStopGrace {
			return ctrl.Result{RequeueAfter: 2 * time.Second}, nil
		}
	}
	wait, err := r.deleteData(ctx, backup)
	if err != nil {
		return ctrl.Result{}, err
	}
	if wait != "" {
		if backup.Status.Phase != kbov1.BackupDeleting || backup.Status.Message != wait {
			backup.Status.Phase, backup.Status.Message = kbov1.BackupDeleting, wait
			if err := r.Status().Update(ctx, backup); err != nil && !apierrors.IsConflict(err) {
				return ctrl.Result{}, err
			}
			r.Recorder.Eventf(backup, nil, r.deletionWaitType(ctx, backup), "DeletionWaits", "Delete", "%s", wait)
		}
		return ctrl.Result{RequeueAfter: notReadyRequeue}, nil
	}
	if err := patchFinalizer(ctx, r.Client, backup, false); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	return ctrl.Result{}, nil
}

// deletionWaitType is the type of the Event of a deletion that waits:
// Normal when it waits only for dependents that are being deleted as well
// (retention deletes a whole chain at once, older Backups go after newer
// ones), Warning otherwise.
func (r *BackupReconciler) deletionWaitType(ctx context.Context, backup *kbov1.Backup) string {
	var backups kbov1.BackupList
	if err := r.Reader.List(ctx, &backups); err != nil {
		return corev1.EventTypeWarning
	}
	names := dependents(backup, backups.Items)
	if len(names) == 0 {
		return corev1.EventTypeWarning
	}
	for i := range backups.Items {
		if slices.Contains(names, backups.Items[i].Name) && backups.Items[i].DeletionTimestamp.IsZero() {
			return corev1.EventTypeWarning
		}
	}
	return corev1.EventTypeNormal
}

// stopAgents deletes the Jobs of a run that have not finished and reports
// whether a pod of the run still runs.
func stopAgents(ctx context.Context, c client.Client, reader client.Reader, label, owner string) (bool, error) {
	selector := client.MatchingLabels{kbov1.LabelManagedBy: kbov1.ManagedByValue, label: owner}
	var jobs batchv1.JobList
	if err := c.List(ctx, &jobs, selector); err != nil {
		return false, err
	}
	for i := range jobs.Items {
		if finished, _ := jobFinished(&jobs.Items[i]); !finished {
			if err := deleteJob(ctx, c, client.ObjectKeyFromObject(&jobs.Items[i])); err != nil {
				return false, err
			}
		}
	}
	var pods corev1.PodList
	if err := reader.List(ctx, &pods, selector); err != nil {
		return false, err
	}
	for i := range pods.Items {
		if phase := pods.Items[i].Status.Phase; phase != corev1.PodSucceeded && phase != corev1.PodFailed {
			return true, nil
		}
	}
	return false, nil
}

// deleteData removes the backup's directory from its storage. It returns a
// reason to wait when the storage cannot be reached right now.
func (r *BackupReconciler) deleteData(ctx context.Context, backup *kbov1.Backup) (wait string, err error) {
	// Only a run that got as far as planning owns a directory. A Backup
	// that was refused because its name was taken must not delete the
	// backup it collided with.
	if backup.Status.Path == "" || backup.Spec.DeletionPolicy == kbov1.DeletionPolicyRetain {
		return "", nil
	}
	// The Backup waits while incremental copies of other Backups are based
	// on its data (docs/design.md §6.2), also when its own data is kept
	// this time: its object is what holds back the deletion of its
	// parents, which those copies need as well. (A Retain Backup is based
	// only on Retain Backups, whose data never goes.) The list comes from
	// the API server: a run that just chose this Backup as a parent may
	// not be in the cache yet.
	var backups kbov1.BackupList
	if err := r.Reader.List(ctx, &backups); err != nil {
		return "", err
	}
	if names := dependents(backup, backups.Items); len(names) > 0 {
		return dependentsMessage(names), nil
	}
	if backup.Annotations[kbov1.AnnotationSkipDataDeletion] == "true" {
		return "", nil
	}
	var storage kbov1.BackupStorage
	if err := r.Get(ctx, types.NamespacedName{Name: backup.Spec.StorageRef.Name}, &storage); err != nil {
		return "", client.IgnoreNotFound(err) // the storage is gone: so is the way to its data
	}
	if !storage.DeletionTimestamp.IsZero() || storage.Spec.ReadOnly {
		return "", nil
	}
	if storage.Status.Phase != kbov1.BackupStorageReady {
		return fmt.Sprintf("waiting for BackupStorage %s to delete the stored data; set the annotation %s=true to delete the object without it",
			storage.Name, kbov1.AnnotationSkipDataDeletion), nil
	}
	gw, err := r.open(ctx, storage.Name)
	if err != nil {
		return "", err
	}
	defer gw.Close()
	if _, err := gw.DeletePrefix(ctx, layout.BackupPrefix(backup.Name)); err != nil {
		return "", fmt.Errorf("delete stored data: %w", err)
	}
	return "", nil
}

func (r *BackupReconciler) open(ctx context.Context, storage string) (gatewayClient, error) {
	return openGateway(ctx, r.Open, r.Config, r.Client, storage)
}

// settleHooksAndSave settles the hooks of a run that ended or is being
// deleted and stores the status. waits says that hooks still run.
func (r *BackupReconciler) settleHooksAndSave(ctx context.Context, backup *kbov1.Backup) (ctrl.Result, bool, error) {
	before := backup.Status.DeepCopy()
	waits := r.settleHooks(backup)
	if !equality.Semantic.DeepEqual(before, &backup.Status) {
		fitStatus(&backup.Status)
		if err := r.Status().Update(ctx, backup); err != nil {
			if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
				return ctrl.Result{RequeueAfter: time.Second}, true, nil
			}
			return ctrl.Result{}, true, fmt.Errorf("update status: %w", err)
		}
	}
	if waits {
		return ctrl.Result{RequeueAfter: runRequeue}, true, nil
	}
	return ctrl.Result{}, false, nil
}

// notifyHook asks for a reconcile of a Backup whose hook ended.
func (r *BackupReconciler) notifyHook(backup types.NamespacedName) {
	if r.hookEvents == nil {
		return
	}
	select {
	case r.hookEvents <- event.GenericEvent{Object: &kbov1.Backup{ObjectMeta: metav1.ObjectMeta{Name: backup.Name}}}:
	default: // the periodic requeue picks it up
	}
}

// joinMessages joins the failure messages of the parts.
func joinMessages(messages []string) string {
	var out strings.Builder
	out.WriteString(messages[0])
	for _, m := range messages[1:] {
		out.WriteString("; " + m)
	}
	return out.String()
}

// SetupWithManager registers the reconciler.
func (r *BackupReconciler) SetupWithManager(mgr ctrl.Manager) error {
	r.hookEvents = make(chan event.GenericEvent, 64)
	return ctrl.NewControllerManagedBy(mgr).
		Named("backup").
		For(&kbov1.Backup{}).
		Owns(&batchv1.Job{}).
		// A storage that becomes ready wakes the Backups that wait for it.
		Watches(&kbov1.BackupStorage{}, handler.EnqueueRequestsFromMapFunc(r.waitingBackups)).
		// A Backup that goes lets the deletion of its parents go on.
		Watches(&kbov1.Backup{}, handler.EnqueueRequestsFromMapFunc(r.parentRequests)).
		// A hook that ended moves its run on at once.
		WatchesRawSource(source.Channel(r.hookEvents, &handler.EnqueueRequestForObject{})).
		WithOptions(controller.Options{MaxConcurrentReconciles: 4}).
		Complete(r)
}

func (r *BackupReconciler) waitingBackups(ctx context.Context, obj client.Object) []reconcile.Request {
	var backups kbov1.BackupList
	if err := r.List(ctx, &backups); err != nil {
		return nil
	}
	var requests []reconcile.Request
	for i := range backups.Items {
		b := &backups.Items[i]
		waits := b.Status.Phase == "" || b.Status.Phase == kbov1.BackupPending || b.Status.Phase == kbov1.BackupDeleting ||
			(b.Status.Phase == kbov1.BackupFailed && b.Status.Path != "")
		if b.Spec.StorageRef.Name == obj.GetName() && waits {
			requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{Name: b.Name}})
		}
	}
	return requests
}

// adoptIndex takes the status of a run from its index when the index is in
// the storage although the object says the run is in progress. That
// happens after the cluster's datastore was restored from a snapshot taken
// during this very run: the run finished long ago, and resuming it would
// overwrite, or delete, what it stored. While the storage cannot be asked,
// it returns an error, so that the run waits instead of going on blind.
func (r *BackupReconciler) adoptIndex(ctx context.Context, backup *kbov1.Backup) (bool, error) {
	gw, err := r.open(ctx, backup.Spec.StorageRef.Name)
	if err != nil {
		return false, fmt.Errorf("look for a finished index: %w", err)
	}
	defer gw.Close()
	index, err := layout.ReadIndex(ctx, gw, backup.Name)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return false, nil // the run has not finished: carry on
	case err != nil:
		return false, fmt.Errorf("look for a finished index: %w", err)
	case index.Backup.UID != backup.UID || !index.Backup.Status.Phase.Finished():
		return false, nil
	}
	backup.Status = index.Backup.Status
	backup.Status.ObservedGeneration = backup.Generation
	return true, nil
}
