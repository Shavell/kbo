package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
	"github.com/Shavell/kbo/internal/gateway"
	"github.com/Shavell/kbo/internal/layout"
)

const (
	timedOutMessage = "the run reached its timeout before this part finished"
	jobGoneMessage  = "the agent's Job disappeared before it reported a result"
)

// getJob reads a Job from the API server; nil when it does not exist.
func getJob(ctx context.Context, reader client.Reader, key types.NamespacedName) (*batchv1.Job, error) {
	var job batchv1.Job
	if err := reader.Get(ctx, key, &job); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return &job, nil
}

// createJob creates a Job; one that exists already is fine.
func createJob(ctx context.Context, c client.Client, job *batchv1.Job) error {
	if err := c.Create(ctx, job); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("create job %s/%s: %w", job.Namespace, job.Name, err)
	}
	return nil
}

// deleteJob deletes a Job and its pods.
func deleteJob(ctx context.Context, c client.Client, key types.NamespacedName) error {
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name}}
	return client.IgnoreNotFound(c.Delete(ctx, job, client.PropagationPolicy(metav1.DeletePropagationBackground)))
}

// watchJob reads the outcome of a part's Job. A Job that is gone, or a run
// that timed out, is an outcome too: done, with the reason as the failure.
func watchJob(ctx context.Context, c client.Client, reader client.Reader, key types.NamespacedName, timedOut bool, now time.Time) (jobOutcome, error) {
	job, err := getJob(ctx, reader, key)
	if err != nil {
		return jobOutcome{}, err
	}
	if job == nil {
		return jobOutcome{Done: true, Failure: jobGoneMessage}, nil
	}
	outcome, err := readJob(ctx, reader, job, now)
	if err != nil {
		return jobOutcome{}, err
	}
	if !outcome.Done && timedOut {
		if err := deleteJob(ctx, c, key); err != nil {
			return jobOutcome{}, err
		}
		return jobOutcome{Done: true, Failure: timedOutMessage, Node: outcome.Node}, nil
	}
	return outcome, nil
}

// backupLabels tie a Job to its Backup and storage.
func backupLabels(backup *kbov1.Backup) map[string]string {
	return map[string]string{kbov1.LabelBackup: backup.Name, kbov1.LabelStorage: backup.Spec.StorageRef.Name}
}

// stepEtcd starts the datastore agent or reads its result. With hold it
// starts nothing and only reads.
func (r *BackupReconciler) stepEtcd(ctx context.Context, backup *kbov1.Backup, access *storageAccess, expires time.Time, timedOut, hold bool) error {
	part := backup.Status.Etcd
	if part == nil || part.Phase.Finished() {
		return nil
	}
	cfg := r.Config
	key := types.NamespacedName{Namespace: cfg.Namespace, Name: jobName(RoleEtcd, string(backup.UID))}

	if part.Phase == kbov1.ComponentPending {
		if timedOut {
			part.Phase, part.Message = kbov1.ComponentFailed, timedOutMessage
			return nil
		}
		if hold {
			return nil // the storage cannot be reached: start nothing now
		}
		plan, err := planDatastore(ctx, r.Reader, &backup.Spec.Etcd)
		if err != nil {
			return err
		}
		switch {
		case plan.Skip != "":
			part.Phase, part.Message = kbov1.ComponentSkipped, plan.Skip
			return nil
		case plan.Failure != "":
			part.Phase, part.Message = kbov1.ComponentFailed, plan.Failure
			return nil
		}
		prefix := layout.EtcdPrefix(backup.Name)
		token, err := access.token(gateway.AccessAdmin, prefix, "backup/"+backup.Name+"/etcd", expires)
		if err != nil {
			return err
		}
		// User 0: the datastore's key files are readable by root only. No
		// capability is needed for that.
		pod := &corev1.PodSecurityContext{
			RunAsUser: ptr.To[int64](0), RunAsGroup: ptr.To[int64](0), RunAsNonRoot: new(false),
			SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		}
		if plan.Distribution == kbov1.EtcdExternal {
			pod = restrictedPod()
			pod.FSGroup = new(nonRootID) // to read the mounted Secret
		}
		tmp, tmpMount := tmpVolume("tmp", "/tmp")
		job, err := cfg.buildJob(r.Scheme, agentJob{
			Name: key.Name, Namespace: key.Namespace, Role: RoleEtcd, Owner: backup,
			Labels:  backupLabels(backup),
			Command: RoleEtcd,
			Env: append(append(gatewayEnv(access, token, prefix), plan.Env...),
				corev1.EnvVar{Name: EnvDistribution, Value: string(plan.Distribution)}),
			Volumes:           append(plan.Volumes, tmp),
			Mounts:            append(plan.Mounts, tmpMount),
			Pod:               pod,
			Container:         restrictedContainer(),
			HostNetwork:       plan.HostNetwork,
			Node:              plan.Node,
			TolerateAll:       plan.Node != "",
			Resources:         backup.Spec.Etcd.Resources,
			PriorityClassName: backup.Spec.PriorityClassName,
			Bandwidth:         bandwidthShare(backup.Spec.Bandwidth, backupAgents(backup)),
			Compression:       backup.Spec.CompressionOrDefault(),
			Deadline:          expires.Add(-tokenMargin).Sub(cfg.now()),
		})
		if err != nil {
			return err
		}
		if err := createJob(ctx, r.Client, job); err != nil {
			return err
		}
		part.Phase, part.Node, part.Message = kbov1.ComponentInProgress, plan.Node, ""
		return nil
	}

	outcome, err := watchJob(ctx, r.Client, r.Reader, key, timedOut, cfg.now())
	if err != nil {
		return err
	}
	switch {
	case !outcome.Done:
		part.Message = outcome.Waiting
	case outcome.Failure != "":
		part.Phase, part.Message = kbov1.ComponentFailed, clip(outcome.Failure)
	case outcome.Result.Skipped:
		part.Phase, part.Message = kbov1.ComponentSkipped, clip(outcome.Result.Message)
	default:
		res := outcome.Result
		part.Phase, part.Message = kbov1.ComponentCompleted, ""
		part.Datastore, part.Version = kbov1.Datastore(res.Datastore), res.Version
		part.Node = firstNonEmpty(res.Node, outcome.Node, part.Node)
		part.SnapshotBytes, part.StoredBytes = res.Bytes, res.StoredBytes
	}
	return nil
}

// stepManifests starts the manifest agent or reads its result. With hold
// it starts nothing and only reads.
func (r *BackupReconciler) stepManifests(ctx context.Context, backup *kbov1.Backup, access *storageAccess, expires time.Time, timedOut, hold bool) error {
	part := backup.Status.Manifests
	if part == nil || part.Phase.Finished() {
		return nil
	}
	cfg := r.Config
	key := types.NamespacedName{Namespace: cfg.Namespace, Name: jobName(RoleManifests, string(backup.UID))}

	if part.Phase == kbov1.ComponentPending {
		if timedOut {
			part.Phase, part.Message = kbov1.ComponentFailed, timedOutMessage
			return nil
		}
		if hold {
			return nil // the storage cannot be reached: start nothing now
		}
		prefix := layout.ManifestsPrefix(backup.Name)
		token, err := access.token(gateway.AccessAdmin, prefix, "backup/"+backup.Name+"/manifests", expires)
		if err != nil {
			return err
		}
		spec, err := json.Marshal(backup.Spec.Manifests)
		if err != nil {
			return err
		}
		env := append(gatewayEnv(access, token, prefix), corev1.EnvVar{Name: EnvSpec, Value: string(spec)})
		if len(backup.Spec.Applications) > 0 {
			apps, err := json.Marshal(backup.Spec.Applications)
			if err != nil {
				return err
			}
			env = append(env, corev1.EnvVar{Name: EnvApplications, Value: string(apps)})
		}
		tmp, tmpMount := tmpVolume("tmp", "/tmp")
		job, err := cfg.buildJob(r.Scheme, agentJob{
			Name: key.Name, Namespace: key.Namespace, Role: RoleManifests, Owner: backup,
			Labels:            backupLabels(backup),
			Command:           RoleManifests,
			Env:               env,
			Volumes:           []corev1.Volume{tmp},
			Mounts:            []corev1.VolumeMount{tmpMount},
			Pod:               restrictedPod(),
			Container:         restrictedContainer(),
			ServiceAccount:    cfg.ManifestsServiceAccount,
			Resources:         backup.Spec.Manifests.Resources,
			PriorityClassName: backup.Spec.PriorityClassName,
			Bandwidth:         bandwidthShare(backup.Spec.Bandwidth, backupAgents(backup)),
			Compression:       backup.Spec.CompressionOrDefault(),
			Deadline:          expires.Add(-tokenMargin).Sub(cfg.now()),
		})
		if err != nil {
			return err
		}
		if err := createJob(ctx, r.Client, job); err != nil {
			return err
		}
		part.Phase, part.Message = kbov1.ComponentInProgress, ""
		return nil
	}

	outcome, err := watchJob(ctx, r.Client, r.Reader, key, timedOut, cfg.now())
	if err != nil {
		return err
	}
	switch {
	case !outcome.Done:
		part.Message = outcome.Waiting
	case outcome.Failure != "":
		part.Phase, part.Message = kbov1.ComponentFailed, clip(outcome.Failure)
	default:
		res := outcome.Result
		part.Phase, part.Message = kbov1.ComponentCompleted, ""
		part.Objects, part.Namespaces, part.ResourceTypes = res.Objects, res.Namespaces, res.ResourceTypes
		part.StoredBytes, part.Warnings = res.StoredBytes, res.Warnings
		for i := range backup.Status.Applications {
			if i < len(res.Applications) {
				backup.Status.Applications[i].Objects = clipTo(res.Applications[i], 1024)
			}
		}
	}
	return nil
}
