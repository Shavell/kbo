package v1alpha1

import "fmt"

// MaxApplications bounds spec.applications of a Backup.
const MaxApplications = 16

// WorkloadKind names the kind of a workload application.
// +kubebuilder:validation:Enum=Deployment;StatefulSet;DaemonSet;CronJob;Job
type WorkloadKind string

// Kinds of workload applications.
const (
	WorkloadDeployment  WorkloadKind = "Deployment"
	WorkloadStatefulSet WorkloadKind = "StatefulSet"
	WorkloadDaemonSet   WorkloadKind = "DaemonSet"
	WorkloadCronJob     WorkloadKind = "CronJob"
	WorkloadJob         WorkloadKind = "Job"
)

// Application names one application a Backup is limited to: a workload
// (kind, namespace and name) or a Helm release (helmRelease). The backup
// holds the application's closure: the object and what it needs to run
// (docs/design.md §5.6).
// +kubebuilder:validation:XValidation:rule="has(self.helmRelease) || (has(self.kind) && has(self.namespace) && has(self.name))",message="an application is a workload (kind, namespace and name) or a helmRelease"
// +kubebuilder:validation:XValidation:rule="!has(self.helmRelease) || (!has(self.kind) && !has(self.namespace) && !has(self.name))",message="a helmRelease application has no kind, namespace or name of its own"
type Application struct {
	// Kind of the workload: Deployment, StatefulSet, DaemonSet, CronJob or Job.
	// +optional
	Kind WorkloadKind `json:"kind,omitempty"`

	// Namespace of the workload.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	Namespace string `json:"namespace,omitempty"`

	// Name of the workload.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name,omitempty"`

	// HelmRelease names a Helm release instead of a workload.
	// +optional
	HelmRelease *HelmReleaseReference `json:"helmRelease,omitempty"`
}

// HelmReleaseReference names a Helm release by the namespace it was
// installed in and its name.
type HelmReleaseReference struct {
	// Namespace the release was installed in ("helm install -n").
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	Namespace string `json:"namespace"`

	// Name of the release.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=53
	Name string `json:"name"`
}

// String names the application in messages and in the status, for
// example "Deployment shop/web" or "HelmRelease shop/web".
func (a Application) String() string {
	if a.HelmRelease != nil {
		return fmt.Sprintf("HelmRelease %s/%s", a.HelmRelease.Namespace, a.HelmRelease.Name)
	}
	return fmt.Sprintf("%s %s/%s", a.Kind, a.Namespace, a.Name)
}

// ApplicationStatus is what one application of spec.applications resolved
// to.
type ApplicationStatus struct {
	// Application names the entry of spec.applications, for example
	// "Deployment shop/web" or "HelmRelease shop/web".
	Application string `json:"application"`

	// Objects counts the stored objects of the application's closure per
	// kind, for example "ConfigMap=1, Deployment=1, Secret=2". Set by the
	// manifests part; an object several applications share counts for
	// each of them.
	// +optional
	// +kubebuilder:validation:MaxLength=1024
	Objects string `json:"objects,omitempty"`

	// Claims is the number of the closure's PersistentVolumeClaims the
	// volumes part copies. Set when the volumes part is planned.
	// +optional
	Claims *int32 `json:"claims,omitempty"`
}
