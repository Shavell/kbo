package controller

import (
	"slices"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
)

// LabelPodSecurityEnforce is the namespace label that names the Pod
// Security level the API server enforces there.
const LabelPodSecurityEnforce = "pod-security.kubernetes.io/enforce"

// Identities a volume agent can run with.
const (
	RunAsRoot     = "Root"
	RunAsWorkload = "Workload"
)

// agentIdentity is the security settings of a volume agent's pod.
type agentIdentity struct {
	// RunAs is RunAsRoot or RunAsWorkload.
	RunAs     string
	Pod       *corev1.PodSecurityContext
	Container *corev1.SecurityContext
}

// volumeIdentity decides who a volume agent runs as (docs/design.md §5.4).
// enforce is the namespace's enforced Pod Security level, consumer a pod
// that uses the claim (nil when none does) and stored the IDs recorded in a
// backup, which a restore falls back to when no pod uses the claim.
func volumeIdentity(requested kbov1.VolumeRunAs, enforce string, consumer *corev1.Pod, claim string, stored *workloadIDs, restore bool) agentIdentity {
	if !runsAsWorkload(requested, enforce) {
		return rootIdentity(restore)
	}
	ids := workloadIDs{User: nonRootID, Group: nonRootID}
	if stored != nil {
		ids = *stored
	}
	if consumer != nil {
		ids = workloadIDsOf(consumer, claim)
	}
	return agentIdentity{
		RunAs: RunAsWorkload,
		Pod: &corev1.PodSecurityContext{
			RunAsUser:          ptr.To(ids.User),
			RunAsGroup:         ptr.To(ids.Group),
			RunAsNonRoot:       ptr.To(ids.User != 0),
			SupplementalGroups: ids.Groups,
			SELinuxOptions:     ids.SELinux,
			SeccompProfile:     &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		},
		Container: restrictedContainer(),
	}
}

// runsAsWorkload reports whether a volume agent takes the workload's
// identity: when asked to, and by default in a namespace that enforces the
// restricted Pod Security level, where user 0 is not admitted.
func runsAsWorkload(requested kbov1.VolumeRunAs, enforce string) bool {
	return requested == kbov1.VolumeRunAsWorkload ||
		(requested != kbov1.VolumeRunAsRoot && enforce == "restricted")
}

// rootIdentity is user 0 with only the capabilities needed to read every
// file, or for a restore to write, own and set the mode of every file. All
// of them are in the set the baseline Pod Security level allows.
func rootIdentity(restore bool) agentIdentity {
	add := []corev1.Capability{"DAC_OVERRIDE"}
	if restore {
		add = []corev1.Capability{"CHOWN", "DAC_OVERRIDE", "FOWNER", "FSETID"}
	}
	container := restrictedContainer()
	container.Capabilities.Add = add
	return agentIdentity{
		RunAs: RunAsRoot,
		Pod: &corev1.PodSecurityContext{
			RunAsUser:      ptr.To[int64](0),
			RunAsGroup:     ptr.To[int64](0),
			RunAsNonRoot:   ptr.To(false),
			SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		},
		Container: container,
	}
}

// restrictedContainer is the container security context every pod of kbo
// starts from; it meets the restricted Pod Security level.
func restrictedContainer() *corev1.SecurityContext {
	return &corev1.SecurityContext{
		AllowPrivilegeEscalation: ptr.To(false),
		ReadOnlyRootFilesystem:   ptr.To(true),
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
	}
}

// restrictedPod is the pod security context of pods that need no
// particular identity.
func restrictedPod() *corev1.PodSecurityContext {
	return &corev1.PodSecurityContext{
		RunAsUser:      ptr.To(nonRootID),
		RunAsGroup:     ptr.To(nonRootID),
		RunAsNonRoot:   ptr.To(true),
		SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
	}
}

// workloadIDs is the identity a workload reaches a volume with.
type workloadIDs struct {
	User    int64
	Group   int64
	Groups  []int64
	SELinux *corev1.SELinuxOptions
}

// workloadIDsOf reads the identity of the container of pod that mounts
// claim: the container's settings win over the pod's; the pod's fsGroup
// becomes a supplemental group, which grants the same access without making
// the kubelet change ownership in the volume. A user the pod does not set
// (the image decides) falls back to 65532.
func workloadIDsOf(pod *corev1.Pod, claim string) workloadIDs {
	ids := workloadIDs{User: nonRootID, Group: -1}
	if sc := pod.Spec.SecurityContext; sc != nil {
		if sc.RunAsUser != nil {
			ids.User = *sc.RunAsUser
		}
		if sc.RunAsGroup != nil {
			ids.Group = *sc.RunAsGroup
		}
		ids.Groups = slices.Clone(sc.SupplementalGroups)
		if sc.FSGroup != nil && !slices.Contains(ids.Groups, *sc.FSGroup) {
			ids.Groups = append(ids.Groups, *sc.FSGroup)
		}
		ids.SELinux = sc.SELinuxOptions.DeepCopy()
	}
	if sc := mountingContainer(pod, claim); sc != nil {
		if sc.RunAsUser != nil {
			ids.User = *sc.RunAsUser
		}
		if sc.RunAsGroup != nil {
			ids.Group = *sc.RunAsGroup
		}
		if sc.SELinuxOptions != nil {
			ids.SELinux = sc.SELinuxOptions.DeepCopy()
		}
	}
	if ids.Group < 0 {
		// Without a group the runtime uses the image's; the user's own
		// number is the usual choice and never grants more than the user has.
		ids.Group = ids.User
	}
	return ids
}

// mountingContainer returns the security context of the first container of
// pod that mounts the claim, nil when it sets none.
func mountingContainer(pod *corev1.Pod, claim string) *corev1.SecurityContext {
	volumes := map[string]bool{}
	for _, v := range pod.Spec.Volumes {
		if v.PersistentVolumeClaim != nil && v.PersistentVolumeClaim.ClaimName == claim {
			volumes[v.Name] = true
		}
	}
	for _, containers := range [][]corev1.Container{pod.Spec.Containers, pod.Spec.InitContainers} {
		for i := range containers {
			for _, m := range containers[i].VolumeMounts {
				if volumes[m.Name] {
					return containers[i].SecurityContext
				}
			}
		}
	}
	return nil
}

// usesClaim reports whether the pod mounts the claim and can still run.
func usesClaim(pod *corev1.Pod, claim string) bool {
	if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
		return false
	}
	for _, v := range pod.Spec.Volumes {
		if v.PersistentVolumeClaim != nil && v.PersistentVolumeClaim.ClaimName == claim {
			return true
		}
	}
	return false
}
