package controller

import (
	"maps"
	"strconv"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	kbov1 "github.com/Shavell/kbo/api/v1alpha1"
)

const (
	// jobTTL is how long a finished Job stays for inspection when the
	// operator does not remove it itself.
	jobTTL = 24 * time.Hour
	// jobBackoffLimit is the number of retries of an agent pod.
	jobBackoffLimit = 1
	// agentContainer is the name of the container of every agent pod.
	agentContainer = "agent"
)

// agentJob describes the Job of one agent.
type agentJob struct {
	Name      string
	Namespace string
	Role      string
	// Owner is the Backup or Restore the Job works for.
	Owner client.Object
	// Labels and Annotations in addition to the common ones.
	Labels      map[string]string
	Annotations map[string]string
	// Command is the agent's name, the argument after "kbo agent".
	Command string
	Env     []corev1.EnvVar
	Volumes []corev1.Volume
	Mounts  []corev1.VolumeMount

	Pod       *corev1.PodSecurityContext
	Container *corev1.SecurityContext

	ServiceAccount string
	HostNetwork    bool
	NodeSelector   map[string]string
	// Node pins the pod to one node.
	Node string
	// TolerateAll lets the pod run on a node whatever its taints.
	TolerateAll bool
	// Resources of the container; the operator's AgentResources when nil.
	Resources *corev1.ResourceRequirements
	// PriorityClassName of the pod; the operator's AgentPriorityClassName
	// when empty.
	PriorityClassName string
	// Bandwidth is the agent's share of its run's spec.bandwidth in bytes
	// per second; 0 for none.
	Bandwidth int64
	// Compression is the zstd level of an agent that stores data.
	Compression kbov1.CompressionLevel
	// Deadline bounds the Job.
	Deadline time.Duration
}

// buildJob returns the Job for an agent.
func (c *Config) buildJob(scheme *runtime.Scheme, spec agentJob) (*batchv1.Job, error) {
	labels := commonLabels(spec.Role)
	maps.Copy(labels, spec.Labels)
	resources := c.AgentResources
	if spec.Resources != nil {
		resources = *spec.Resources
	}
	env := append([]corev1.EnvVar{
		{Name: EnvNodeName, ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "spec.nodeName"}}},
	}, spec.Env...)
	if c.ChunkSize > 0 {
		env = append(env, corev1.EnvVar{Name: EnvChunkSize, Value: strconv.FormatInt(c.ChunkSize, 10)})
	}
	if spec.Compression != "" {
		env = append(env, corev1.EnvVar{Name: EnvCompression, Value: string(spec.Compression)})
	}
	annotations := maps.Clone(spec.Annotations)
	if spec.Bandwidth > 0 {
		env = append(env, corev1.EnvVar{Name: EnvBandwidth, Value: strconv.FormatInt(spec.Bandwidth, 10)})
		if annotations == nil {
			annotations = map[string]string{}
		}
		annotations[kbov1.AnnotationBandwidth] = bandwidthAnnotation(spec.Bandwidth)
	}
	priorityClass := spec.PriorityClassName
	if priorityClass == "" {
		priorityClass = c.AgentPriorityClassName
	}
	pod := corev1.PodSpec{
		RestartPolicy:                 corev1.RestartPolicyNever,
		PriorityClassName:             priorityClass,
		ServiceAccountName:            spec.ServiceAccount,
		AutomountServiceAccountToken:  new(spec.ServiceAccount != ""),
		EnableServiceLinks:            new(false),
		TerminationGracePeriodSeconds: ptr.To[int64](30),
		SecurityContext:               spec.Pod,
		HostNetwork:                   spec.HostNetwork,
		NodeSelector:                  spec.NodeSelector,
		Volumes:                       spec.Volumes,
		Containers: []corev1.Container{{
			Name:                     agentContainer,
			Image:                    c.Image,
			ImagePullPolicy:          c.ImagePullPolicy,
			Args:                     []string{"agent", spec.Command},
			Env:                      env,
			VolumeMounts:             spec.Mounts,
			SecurityContext:          spec.Container,
			Resources:                resources,
			TerminationMessagePolicy: corev1.TerminationMessageReadFile,
		}},
	}
	if spec.HostNetwork {
		// Cluster DNS, so that the gateway's Service name resolves.
		pod.DNSPolicy = corev1.DNSClusterFirstWithHostNet
	}
	if spec.Node != "" {
		pod.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
				NodeSelectorTerms: []corev1.NodeSelectorTerm{{
					MatchFields: []corev1.NodeSelectorRequirement{{
						Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: []string{spec.Node},
					}},
				}},
			},
		}}
	}
	if spec.TolerateAll {
		pod.Tolerations = []corev1.Toleration{{Operator: corev1.TolerationOpExists}}
	}
	for _, name := range c.ImagePullSecrets {
		pod.ImagePullSecrets = append(pod.ImagePullSecrets, corev1.LocalObjectReference{Name: name})
	}

	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:        spec.Name,
			Namespace:   spec.Namespace,
			Labels:      labels,
			Annotations: annotations,
		},
		Spec: batchv1.JobSpec{
			BackoffLimit:            ptr.To[int32](jobBackoffLimit),
			TTLSecondsAfterFinished: new(int32(jobTTL.Seconds())),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels, Annotations: annotations},
				Spec:       pod,
			},
		},
	}
	if spec.Deadline > 0 {
		job.Spec.ActiveDeadlineSeconds = new(int64(max(spec.Deadline, time.Minute).Seconds()))
	}
	if err := controllerutil.SetControllerReference(spec.Owner, job, scheme); err != nil {
		return nil, err
	}
	return job, nil
}

// gatewayEnv is the environment that connects an agent to a gateway.
func gatewayEnv(access *storageAccess, token, prefix string) []corev1.EnvVar {
	return []corev1.EnvVar{
		{Name: EnvGatewayURL, Value: access.url},
		{Name: EnvGatewayCA, Value: string(access.ca)},
		{Name: EnvGatewayToken, Value: token},
		{Name: EnvPrefix, Value: prefix},
	}
}

// tmpVolume is a small scratch directory for a pod with a read-only root
// file system.
func tmpVolume(name, path string) (corev1.Volume, corev1.VolumeMount) {
	return corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
		corev1.VolumeMount{Name: name, MountPath: path}
}

// hostVolume is a read-only mount of a directory of the node.
func hostVolume(name, hostPath, mountPath string) (corev1.Volume, corev1.VolumeMount) {
	return corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{
			HostPath: &corev1.HostPathVolumeSource{Path: hostPath, Type: ptr.To(corev1.HostPathDirectory)},
		}},
		corev1.VolumeMount{Name: name, MountPath: mountPath, ReadOnly: true}
}

// jobFinished reports whether a Job reached a final condition and whether
// that is success.
func jobFinished(job *batchv1.Job) (finished, succeeded bool) {
	for _, c := range job.Status.Conditions {
		if c.Status != corev1.ConditionTrue {
			continue
		}
		switch c.Type {
		case batchv1.JobComplete:
			return true, true
		case batchv1.JobFailed:
			return true, false
		}
	}
	return false, false
}

// jobFailure returns the reason a Job failed, from its Failed condition.
func jobFailure(job *batchv1.Job) string {
	for _, c := range job.Status.Conditions {
		if c.Type == batchv1.JobFailed && c.Status == corev1.ConditionTrue {
			return strings.TrimSpace(c.Reason + ": " + c.Message)
		}
	}
	return ""
}
