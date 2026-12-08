package restore

import "github.com/Shavell/kbo/internal/filter"

// bucket is a group of resource types that is applied in one pass over the
// archive. The buckets are applied in the order of their values; inside a
// bucket objects are applied in the order of the archive, which is sorted
// by path: cluster-scoped objects first, then namespace by namespace, each
// by group and resource name.
type bucket int

const (
	bucketNamespaces bucket = iota
	bucketDefinitions
	bucketStorageClasses
	bucketVolumes
	bucketClaims
	bucketServiceAccounts
	bucketSecrets
	bucketConfigMaps
	bucketLimits
	bucketPriorityClasses
	bucketRBAC
	bucketServices
	bucketRest
	bucketWorkloads
	bucketExtensions
	bucketCount
)

// lastPreVolumes is the last bucket of the pre-volumes stage: what has to
// exist before the contents of the volumes can be restored.
const lastPreVolumes = bucketClaims

var bucketNames = [bucketCount]string{
	"namespaces", "custom resource definitions", "storage classes", "persistent volumes",
	"persistent volume claims", "service accounts", "secrets", "config maps",
	"limit ranges and resource quotas", "priority classes", "RBAC", "services",
	"other resources", "workloads", "webhook configurations and API services",
}

func (b bucket) String() string { return bucketNames[b] }

// stage returns the stage the bucket belongs to.
func (b bucket) stage() Stage {
	if b <= lastPreVolumes {
		return StagePreVolumes
	}
	return StagePostVolumes
}

// API groups of the resource types the agent treats specially.
const (
	groupDefinitions = "apiextensions.k8s.io"
	groupRBAC        = "rbac.authorization.k8s.io"
	groupAdmission   = "admissionregistration.k8s.io"
)

// Resource types the selection and the namespace mapping look for.
var (
	resNamespaces          = filter.Resource{Resource: "namespaces"}
	resDefinitions         = filter.Resource{Group: groupDefinitions, Resource: "customresourcedefinitions"}
	resVolumes             = filter.Resource{Resource: "persistentvolumes"}
	resClaims              = filter.Resource{Resource: "persistentvolumeclaims"}
	resRoleBindings        = filter.Resource{Group: groupRBAC, Resource: "rolebindings"}
	resClusterRoleBindings = filter.Resource{Group: groupRBAC, Resource: "clusterrolebindings"}
)

// buckets assigns the resource types with a fixed place in the order;
// every other type is in bucketRest.
var buckets = map[filter.Resource]bucket{
	resNamespaces:  bucketNamespaces,
	resDefinitions: bucketDefinitions,
	{Group: "storage.k8s.io", Resource: "storageclasses"}: bucketStorageClasses,
	resVolumes: bucketVolumes,
	resClaims:  bucketClaims,

	{Resource: "serviceaccounts"}:                                        bucketServiceAccounts,
	{Resource: "secrets"}:                                                bucketSecrets,
	{Resource: "configmaps"}:                                             bucketConfigMaps,
	{Resource: "limitranges"}:                                            bucketLimits,
	{Resource: "resourcequotas"}:                                         bucketLimits,
	{Group: "scheduling.k8s.io", Resource: "priorityclasses"}:            bucketPriorityClasses,
	{Group: groupRBAC, Resource: "clusterroles"}:                         bucketRBAC,
	{Group: groupRBAC, Resource: "roles"}:                                bucketRBAC,
	resClusterRoleBindings:                                               bucketRBAC,
	resRoleBindings:                                                      bucketRBAC,
	{Resource: "services"}:                                               bucketServices,
	{Group: "apps", Resource: "deployments"}:                             bucketWorkloads,
	{Group: "apps", Resource: "statefulsets"}:                            bucketWorkloads,
	{Group: "apps", Resource: "daemonsets"}:                              bucketWorkloads,
	{Group: "batch", Resource: "jobs"}:                                   bucketWorkloads,
	{Group: "batch", Resource: "cronjobs"}:                               bucketWorkloads,
	{Group: groupAdmission, Resource: "mutatingwebhookconfigurations"}:   bucketExtensions,
	{Group: groupAdmission, Resource: "validatingwebhookconfigurations"}: bucketExtensions,
	{Group: "apiregistration.k8s.io", Resource: "apiservices"}:           bucketExtensions,
}

// bucketOf returns the bucket of a resource type.
func bucketOf(res filter.Resource) bucket {
	if b, ok := buckets[res]; ok {
		return b
	}
	return bucketRest
}
